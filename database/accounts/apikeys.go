package accounts

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/utils"
	"gorm.io/gorm"
)

const (
	LegacyAPIKeyID      = "00000000-0000-0000-0000-000000000000"
	apiKeySecretPrefix  = "kmk_"
	apiKeyRandomLength  = 40
	apiKeyDisplayPrefix = 12
)

var (
	ErrAPIKeyNotFound = errors.New("API key not found")
)

type APIKeyAuthResult struct {
	ID          string
	Name        string
	Scopes      []string
	DataMasking bool
	IsLegacy    bool
}

type CreateAPIKeyInput struct {
	UserUUID    string
	Name        string
	Description string
	Scopes      []string
	AllowedIPs  []string
	DataMasking *bool
	ExpiresAt   *time.Time
}

type UpdateAPIKeyInput struct {
	Name            *string
	Description     *string
	Scopes          *[]string
	AllowedIPs      *[]string
	DataMasking     *bool
	Enabled         *bool
	ExpiresAt       *time.Time
	ClearExpiration bool
}

type pendingAPIKeyUsage struct {
	count      int64
	lastUsedAt time.Time
	lastUsedIP string
}

var (
	apiKeyUsageMu         sync.Mutex
	pendingAPIKeyUsageMap = map[string]*pendingAPIKeyUsage{}
)

// GenerateAPIKeySecret creates a new prefixed API key secret along with its
// safe display prefix, last 4 chars, and SHA-256 hash.
func GenerateAPIKeySecret() (raw string, prefix string, last4 string, hash string) {
	raw = apiKeySecretPrefix + utils.GenerateRandomString(apiKeyRandomLength)
	prefix, last4 = extractKeyAffixes(raw)
	hash = HashAPIKey(raw)
	return raw, prefix, last4, hash
}

func extractKeyAffixes(raw string) (prefix string, last4 string) {
	prefix = raw
	if len(prefix) > apiKeyDisplayPrefix {
		prefix = prefix[:apiKeyDisplayPrefix]
	}
	last4 = raw
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	return prefix, last4
}

// HashAPIKey returns the hex-encoded SHA-256 digest of a raw API key.
func HashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ValidateAllowedIPs parses, normalizes, and deduplicates an IP/CIDR allowlist.
func ValidateAllowedIPs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		entry := strings.TrimSpace(item)
		if entry == "" {
			continue
		}
		var canonical string
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", entry, err)
			}
			canonical = prefix.Masked().String()
		} else {
			addr, err := netip.ParseAddr(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid IP address %q: %w", entry, err)
			}
			canonical = addr.Unmap().String()
		}
		if _, ok := seen[canonical]; !ok {
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}
	return out, nil
}

func parseClientIPAddr(clientIP string) (netip.Addr, bool) {
	s := strings.TrimSpace(clientIP)
	if s == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap(), true
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// MatchesAllowedIPs checks whether clientIP satisfies the configured allowlist.
// An empty allowlist allows all IPs.
func MatchesAllowedIPs(clientIP string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	addr, ok := parseClientIPAddr(clientIP)
	if !ok {
		return false
	}
	for _, raw := range allowed {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if prefix, err := netip.ParsePrefix(entry); err == nil {
				if prefix.Contains(addr) {
					return true
				}
			}
			continue
		}
		if allowedAddr, err := netip.ParseAddr(entry); err == nil {
			if addr == allowedAddr.Unmap() {
				return true
			}
		}
	}
	return false
}

func recordAPIKeyUsage(id, clientIP string, now time.Time) {
	ip := strings.TrimSpace(clientIP)
	apiKeyUsageMu.Lock()
	entry, ok := pendingAPIKeyUsageMap[id]
	if !ok {
		entry = &pendingAPIKeyUsage{}
		pendingAPIKeyUsageMap[id] = entry
	}
	entry.count++
	entry.lastUsedAt = now
	if ip != "" {
		entry.lastUsedIP = ip
	}
	apiKeyUsageMu.Unlock()
}

func mergePendingUsage(key *models.APIKey) {
	if key == nil {
		return
	}
	apiKeyUsageMu.Lock()
	pending, ok := pendingAPIKeyUsageMap[key.ID]
	var snap pendingAPIKeyUsage
	if ok && pending != nil {
		snap = *pending
	}
	apiKeyUsageMu.Unlock()

	if !ok || snap.count == 0 {
		return
	}
	key.UsageCount += snap.count
	if key.LastUsedAt == nil || snap.lastUsedAt.After(*key.LastUsedAt) {
		ts := snap.lastUsedAt
		key.LastUsedAt = &ts
		if snap.lastUsedIP != "" {
			key.LastUsedIP = snap.lastUsedIP
		}
	}
}

// FlushAPIKeyUsage persists coalesced in-memory API key usage counters to the database.
func FlushAPIKeyUsage(ctx context.Context) error {
	db := dbcore.GetDBInstanceIfInitialized()
	if db == nil {
		return nil
	}

	apiKeyUsageMu.Lock()
	if len(pendingAPIKeyUsageMap) == 0 {
		apiKeyUsageMu.Unlock()
		return nil
	}
	batch := pendingAPIKeyUsageMap
	pendingAPIKeyUsageMap = map[string]*pendingAPIKeyUsage{}
	apiKeyUsageMu.Unlock()

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for id, usage := range batch {
			if usage == nil || usage.count == 0 {
				continue
			}
			ts := usage.lastUsedAt
			updates := map[string]any{
				"usage_count":  gorm.Expr("usage_count + ?", usage.count),
				"last_used_at": &ts,
			}
			if usage.lastUsedIP != "" {
				updates["last_used_ip"] = usage.lastUsedIP
			}
			if err := tx.Model(&models.APIKey{}).Where("id = ?", id).Updates(updates).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		apiKeyUsageMu.Lock()
		for id, failed := range batch {
			if failed == nil || failed.count == 0 {
				continue
			}
			cur, ok := pendingAPIKeyUsageMap[id]
			if !ok {
				pendingAPIKeyUsageMap[id] = failed
				continue
			}
			cur.count += failed.count
			if failed.lastUsedAt.After(cur.lastUsedAt) {
				cur.lastUsedAt = failed.lastUsedAt
				if failed.lastUsedIP != "" {
					cur.lastUsedIP = failed.lastUsedIP
				}
			}
		}
		apiKeyUsageMu.Unlock()
		return err
	}
	return nil
}

// AuthenticateAPIKey verifies an Authorization header ("Bearer <secret>")
// against hashed DB API keys first, falling back to the legacy config key.
func AuthenticateAPIKey(authHeader, clientIP string, recordUsage bool) (*APIKeyAuthResult, bool) {
	const bearerPrefix = "Bearer "
	if !strings.HasPrefix(authHeader, bearerPrefix) {
		return nil, false
	}
	rawToken := authHeader[len(bearerPrefix):]
	if strings.HasPrefix(strings.TrimSpace(rawToken), MCPOAuthAccessTokenPrefix) {
		// MCP OAuth tokens are stored separately and validated on /api/mcp;
		// skip api_keys lookup and never count them against apiKeyIPLimiter.
		return nil, false
	}
	if clientIP != "" {
		if limited, _ := CheckAPIKeyRateLimit(clientIP); limited {
			return nil, false
		}
	}
	if len(rawToken) < 12 {
		if clientIP != "" {
			RecordAPIKeyFailure(clientIP)
		}
		return nil, false
	}

	if db := dbcore.GetDBInstanceIfInitialized(); db != nil {
		keyHash := HashAPIKey(rawToken)
		var key models.APIKey
		err := db.Where("key_hash = ?", keyHash).First(&key).Error
		if err == nil {
			now := time.Now().UTC()
			rejectReason := ""
			switch {
			case !key.Enabled:
				rejectReason = "disabled"
			case key.ExpiresAt != nil && !now.Before(*key.ExpiresAt):
				rejectReason = "expired"
			case !MatchesAllowedIPs(clientIP, key.AllowedIPs):
				rejectReason = "ip_denied"
			}
			if rejectReason != "" {
				if clientIP != "" {
					RecordAPIKeyFailure(clientIP)
				}
				if recordUsage && shouldAuditAPIKeyRejection(key.ID, rejectReason, clientIP, now) {
					auditlog.Log(
						clientIP,
						key.ID,
						fmt.Sprintf("API key rejected: id=%s, name=%q, reason=%s", key.ID, key.Name, rejectReason),
						"warn",
					)
				}
				return nil, false
			}
			if recordUsage {
				recordAPIKeyUsage(key.ID, clientIP, now)
			}
			return &APIKeyAuthResult{
				ID:          key.ID,
				Name:        key.Name,
				Scopes:      []string(key.Scopes),
				DataMasking: key.DataMasking,
				IsLegacy:    key.IsLegacy,
			}, true
		}
	}

	legacyKey, err := config.GetAs[string](config.ApiKeyKey, "")
	if err == nil && len(legacyKey) >= 12 && subtle.ConstantTimeCompare([]byte(rawToken), []byte(legacyKey)) == 1 {
		return &APIKeyAuthResult{
			ID:       LegacyAPIKeyID,
			Name:     "Legacy API Key",
			Scopes:   []string{rpc.ScopeFullAdmin},
			IsLegacy: true,
		}, true
	}
	if clientIP != "" {
		RecordAPIKeyFailure(clientIP)
	}
	return nil, false
}

func validateAPIKeyNameAndDesc(name, description string) (string, string, error) {
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if name == "" {
		return "", "", errors.New("API key name is required")
	}
	if utf8.RuneCountInString(name) > 100 {
		return "", "", errors.New("API key name must be at most 100 characters")
	}
	if utf8.RuneCountInString(description) > 500 {
		return "", "", errors.New("API key description must be at most 500 characters")
	}
	return name, description, nil
}

func ListAPIKeys() ([]models.APIKey, error) {
	db := dbcore.GetDBInstance()
	var keys []models.APIKey
	if err := db.Order("created_at desc").Find(&keys).Error; err != nil {
		return nil, err
	}
	for i := range keys {
		mergePendingUsage(&keys[i])
	}
	return keys, nil
}

func GetAPIKeyByID(id string) (*models.APIKey, error) {
	db := dbcore.GetDBInstance()
	var key models.APIKey
	if err := db.Where("id = ?", id).First(&key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrAPIKeyNotFound
		}
		return nil, err
	}
	mergePendingUsage(&key)
	return &key, nil
}

func CreateAPIKey(input CreateAPIKeyInput) (*models.APIKey, string, error) {
	name, desc, err := validateAPIKeyNameAndDesc(input.Name, input.Description)
	if err != nil {
		return nil, "", err
	}
	scopes, err := rpc.NormalizeScopes(input.Scopes)
	if err != nil {
		return nil, "", err
	}
	allowedIPs, err := ValidateAllowedIPs(input.AllowedIPs)
	if err != nil {
		return nil, "", err
	}

	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		exp := input.ExpiresAt.UTC()
		if !exp.After(time.Now().UTC()) {
			return nil, "", errors.New("expiration time must be in the future")
		}
		expiresAt = &exp
	}

	dataMasking := true
	if input.DataMasking != nil {
		dataMasking = *input.DataMasking
	}

	raw, prefix, last4, hash := GenerateAPIKeySecret()
	record := models.APIKey{
		ID:          uuid.New().String(),
		UserUUID:    input.UserUUID,
		Name:        name,
		Description: desc,
		KeyPrefix:   prefix,
		KeyLast4:    last4,
		KeyHash:     hash,
		Scopes:      models.StringArray(scopes),
		AllowedIPs:  models.StringArray(allowedIPs),
		DataMasking: dataMasking,
		Enabled:     true,
		ExpiresAt:   expiresAt,
	}

	db := dbcore.GetDBInstance()
	if err := db.Create(&record).Error; err != nil {
		return nil, "", err
	}
	return &record, raw, nil
}

func UpdateAPIKey(id string, input UpdateAPIKeyInput) (*models.APIKey, error) {
	db := dbcore.GetDBInstance()
	var key models.APIKey
	if err := db.Where("id = ?", id).First(&key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrAPIKeyNotFound
		}
		return nil, err
	}

	updates := map[string]any{
		"updated_at": time.Now().UTC(),
	}
	if input.Name != nil || input.Description != nil {
		nextName := key.Name
		if input.Name != nil {
			nextName = *input.Name
		}
		nextDesc := key.Description
		if input.Description != nil {
			nextDesc = *input.Description
		}
		cleanName, cleanDesc, err := validateAPIKeyNameAndDesc(nextName, nextDesc)
		if err != nil {
			return nil, err
		}
		if input.Name != nil {
			updates["name"] = cleanName
		}
		if input.Description != nil {
			updates["description"] = cleanDesc
		}
	}
	if input.Scopes != nil {
		scopes, err := rpc.NormalizeScopes(*input.Scopes)
		if err != nil {
			return nil, err
		}
		updates["scopes"] = models.StringArray(scopes)
	}
	if input.AllowedIPs != nil {
		allowedIPs, err := ValidateAllowedIPs(*input.AllowedIPs)
		if err != nil {
			return nil, err
		}
		updates["allowed_ips"] = models.StringArray(allowedIPs)
	}
	if input.DataMasking != nil {
		updates["data_masking"] = *input.DataMasking
	}
	if input.Enabled != nil {
		updates["enabled"] = *input.Enabled
	}
	if input.ClearExpiration {
		updates["expires_at"] = nil
	} else if input.ExpiresAt != nil {
		exp := input.ExpiresAt.UTC()
		if !exp.After(time.Now().UTC()) {
			return nil, errors.New("expiration time must be in the future")
		}
		updates["expires_at"] = &exp
	}

	if err := db.Model(&models.APIKey{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		return nil, err
	}
	return GetAPIKeyByID(id)
}

func RotateAPIKey(id string, expiresAt *time.Time, clearExpiration bool) (*models.APIKey, string, error) {
	db := dbcore.GetDBInstance()
	var key models.APIKey
	if err := db.Where("id = ?", id).First(&key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", ErrAPIKeyNotFound
		}
		return nil, "", err
	}

	raw, prefix, last4, hash := GenerateAPIKeySecret()
	updates := map[string]any{
		"key_prefix": prefix,
		"key_last4":  last4,
		"key_hash":   hash,
		"is_legacy":  false,
		"updated_at": time.Now().UTC(),
	}
	if clearExpiration {
		updates["expires_at"] = nil
	} else if expiresAt != nil {
		exp := expiresAt.UTC()
		if !exp.After(time.Now().UTC()) {
			return nil, "", errors.New("expiration time must be in the future")
		}
		updates["expires_at"] = &exp
	}

	if err := db.Model(&models.APIKey{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		return nil, "", err
	}
	updated, err := GetAPIKeyByID(id)
	if err != nil {
		return nil, "", err
	}
	return updated, raw, nil
}

func DeleteAPIKey(id string) error {
	apiKeyUsageMu.Lock()
	delete(pendingAPIKeyUsageMap, id)
	apiKeyUsageMu.Unlock()

	db := dbcore.GetDBInstance()
	res := db.Where("id = ?", id).Delete(&models.APIKey{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrAPIKeyNotFound
	}
	return nil
}
