package accounts

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/utils"
	"gorm.io/gorm"
)

const (
	MCPOAuthAccessTokenPrefix  = "kmo_at_"
	MCPOAuthRefreshTokenPrefix = "kmo_rt_"
	MCPOAuthClientIDPrefix     = "kmc_"
	MCPOAuthClientSecretPrefix = "kms_"

	mcpOAuthAccessRandomLen  = 40
	mcpOAuthRefreshRandomLen = 48
	mcpOAuthClientIDLen      = 24
	mcpOAuthClientSecretLen  = 48

	mcpOAuthDefaultAccessTTL  = 1 * time.Hour
	mcpOAuthDefaultRefreshTTL = 30 * 24 * time.Hour
	mcpOAuthStaleClientTTL    = 30 * 24 * time.Hour
	mcpOAuthMaxRedirectURIs   = 10
	mcpOAuthMaxClientNameLen  = 120
	mcpOAuthMaxDescLen        = 500
)

var (
	ErrMCPOAuthClientNotFound = errors.New("MCP OAuth client not found")
	ErrMCPOAuthGrantNotFound  = errors.New("MCP OAuth grant not found")
	ErrMCPOAuthInvalidGrant = errors.New("invalid or expired OAuth grant")
	ErrMCPOAuthRateLimited  = errors.New("too many invalid MCP OAuth token attempts")
	ErrMCPOAuthAuthMethod   = errors.New("unsupported token_endpoint_auth_method")
)

// MCPOAuthAuthResult holds validated principal metadata for an MCP OAuth access token.
type MCPOAuthAuthResult struct {
	ID          string
	ClientID    string
	ClientName  string
	UserUUID    string
	Resource    string
	Scopes      []string
	DataMasking bool
}

// CreateMCPOAuthGrantInput specifies parameters for issuing a new MCP OAuth grant.
type CreateMCPOAuthGrantInput struct {
	ClientID         string
	ClientName       string
	Description      string
	UserUUID         string
	Resource         string
	Scopes           []string
	DataMasking      *bool
	AccessTTL        time.Duration
	RefreshExpiresAt *time.Time
	NoRefreshExpiry  bool
}

// UpdateMCPOAuthGrantInput specifies mutable fields for an MCP OAuth grant.
type UpdateMCPOAuthGrantInput struct {
	Name            *string
	Description     *string
	Scopes          *[]string
	DataMasking     *bool
	Enabled         *bool
	ExpiresAt       *time.Time
	ClearExpiration bool
}

// NormalizeMCPOAuthResource trims surrounding whitespace and trailing slashes.
func NormalizeMCPOAuthResource(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// MCPOAuthResourceMatches compares two resource URIs ignoring trailing slashes.
func MCPOAuthResourceMatches(a, b string) bool {
	na := NormalizeMCPOAuthResource(a)
	nb := NormalizeMCPOAuthResource(b)
	return na != "" && na == nb
}

func isLoopbackHostname(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// ValidateMCPOAuthRedirectURIs validates DCR redirect URIs according to OAuth 2.1 rules.
func ValidateMCPOAuthRedirectURIs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("at least one redirect_uri is required")
	}
	if len(raw) > mcpOAuthMaxRedirectURIs {
		return nil, fmt.Errorf("at most %d redirect_uris are allowed", mcpOAuthMaxRedirectURIs)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		entry := strings.TrimSpace(item)
		if entry == "" {
			return nil, errors.New("redirect_uri must not be empty")
		}
		if strings.Contains(entry, "#") {
			return nil, fmt.Errorf("redirect_uri %q must not contain a fragment", entry)
		}
		u, err := url.Parse(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid redirect_uri %q: %w", entry, err)
		}
		if u.Fragment != "" {
			return nil, fmt.Errorf("redirect_uri %q must not contain a fragment", entry)
		}
		if u.User != nil {
			return nil, fmt.Errorf("redirect_uri %q must not contain userinfo", entry)
		}
		scheme := strings.ToLower(u.Scheme)
		hostname := u.Hostname()
		if hostname == "" {
			return nil, fmt.Errorf("redirect_uri %q must include a host", entry)
		}
		switch scheme {
		case "https":
			// allowed
		case "http":
			if !isLoopbackHostname(hostname) {
				return nil, fmt.Errorf("redirect_uri %q must use https or loopback http", entry)
			}
		default:
			return nil, fmt.Errorf("redirect_uri %q uses unsupported scheme %q", entry, u.Scheme)
		}
		if _, ok := seen[entry]; !ok {
			seen[entry] = struct{}{}
			out = append(out, entry)
		}
	}
	return out, nil
}

func validateMCPOAuthClientName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "MCP Client"
	}
	runes := []rune(name)
	if len(runes) > mcpOAuthMaxClientNameLen {
		return strings.TrimSpace(string(runes[:mcpOAuthMaxClientNameLen]))
	}
	return name
}

func validateMCPOAuthGrantNameAndDesc(name, description string) (string, string, error) {
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if name == "" {
		return "", "", errors.New("name is required")
	}
	if utf8.RuneCountInString(name) > mcpOAuthMaxClientNameLen {
		return "", "", fmt.Errorf("name must be at most %d characters", mcpOAuthMaxClientNameLen)
	}
	if utf8.RuneCountInString(description) > mcpOAuthMaxDescLen {
		return "", "", fmt.Errorf("description must be at most %d characters", mcpOAuthMaxDescLen)
	}
	return name, description, nil
}

func cleanupStaleMCPOAuthClients(db *gorm.DB, now time.Time) {
	cutoff := now.Add(-mcpOAuthStaleClientTTL)
	_ = db.Where(
		"((last_used_at IS NULL AND created_at < ?) OR (last_used_at IS NOT NULL AND last_used_at < ?)) AND NOT EXISTS (SELECT 1 FROM mcp_oauth_grants WHERE mcp_oauth_grants.client_id = mcp_oauth_clients.client_id AND mcp_oauth_grants.revoked_at IS NULL)",
		cutoff, cutoff,
	).Delete(&models.MCPOAuthClient{}).Error
}

// CreateMCPOAuthClient dynamically registers a new OAuth 2.1 public client.
func CreateMCPOAuthClient(name string, redirectURIs []string) (*models.MCPOAuthClient, error) {
	client, _, err := CreateMCPOAuthClientWithAuth(name, redirectURIs, "none")
	return client, err
}

// CreateMCPOAuthClientWithAuth dynamically registers a new OAuth 2.1 client supporting
// "none", "client_secret_post", and "client_secret_basic". When a confidential auth method
// is chosen, a plaintext client_secret (kms_...) is generated and returned once.
func CreateMCPOAuthClientWithAuth(name string, redirectURIs []string, tokenEndpointAuthMethod string) (*models.MCPOAuthClient, string, error) {
	authMethod := strings.ToLower(strings.TrimSpace(tokenEndpointAuthMethod))
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		return nil, "", fmt.Errorf("%w: %q (supported: none, client_secret_post, client_secret_basic)", ErrMCPOAuthAuthMethod, tokenEndpointAuthMethod)
	}

	validatedURIs, err := ValidateMCPOAuthRedirectURIs(redirectURIs)
	if err != nil {
		return nil, "", err
	}
	db := dbcore.GetDBInstance()
	now := time.Now().UTC()
	cleanupStaleMCPOAuthClients(db, now)

	var (
		clientSecret     string
		clientSecretHash string
	)
	if authMethod == "client_secret_post" || authMethod == "client_secret_basic" {
		clientSecret = MCPOAuthClientSecretPrefix + utils.GenerateRandomString(mcpOAuthClientSecretLen)
		clientSecretHash = HashAPIKey(clientSecret)
	}

	client := models.MCPOAuthClient{
		ClientID:                MCPOAuthClientIDPrefix + utils.GenerateRandomString(mcpOAuthClientIDLen),
		ClientName:              validateMCPOAuthClientName(name),
		RedirectURIs:            models.StringArray(validatedURIs),
		TokenEndpointAuthMethod: authMethod,
		ClientSecretHash:        clientSecretHash,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(&client).Error; err != nil {
		return nil, "", err
	}
	return &client, clientSecret, nil
}

// VerifyMCPOAuthClientSecret checks rawSecret against the client's stored SHA-256 hash in constant time.
func VerifyMCPOAuthClientSecret(client *models.MCPOAuthClient, rawSecret string) bool {
	if client == nil || client.ClientSecretHash == "" || rawSecret == "" {
		return false
	}
	gotHash := HashAPIKey(rawSecret)
	return subtle.ConstantTimeCompare([]byte(gotHash), []byte(client.ClientSecretHash)) == 1
}

// GetMCPOAuthClientByRefreshToken returns the client registered for the grant currently holding rawRefreshToken.
func GetMCPOAuthClientByRefreshToken(rawRefreshToken string) (*models.MCPOAuthClient, error) {
	rawRefreshToken = strings.TrimSpace(rawRefreshToken)
	if !strings.HasPrefix(rawRefreshToken, MCPOAuthRefreshTokenPrefix) {
		return nil, ErrMCPOAuthClientNotFound
	}
	db := dbcore.GetDBInstance()
	var grant models.MCPOAuthGrant
	if err := db.Select("client_id").Where("refresh_token_hash = ? AND revoked_at IS NULL", HashAPIKey(rawRefreshToken)).First(&grant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMCPOAuthClientNotFound
		}
		return nil, err
	}
	return GetMCPOAuthClient(grant.ClientID)
}

// GetMCPOAuthClient loads a registered MCP OAuth client by its client ID.
func GetMCPOAuthClient(clientID string) (*models.MCPOAuthClient, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, ErrMCPOAuthClientNotFound
	}
	db := dbcore.GetDBInstance()
	var client models.MCPOAuthClient
	if err := db.Where("client_id = ?", clientID).First(&client).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMCPOAuthClientNotFound
		}
		return nil, err
	}
	return &client, nil
}

func generateMCPOAuthAccessToken() string {
	return MCPOAuthAccessTokenPrefix + utils.GenerateRandomString(mcpOAuthAccessRandomLen)
}

func generateMCPOAuthRefreshToken() string {
	return MCPOAuthRefreshTokenPrefix + utils.GenerateRandomString(mcpOAuthRefreshRandomLen)
}

// CreateMCPOAuthGrant creates a new OAuth 2.1 grant and returns plaintext tokens once.
func CreateMCPOAuthGrant(in CreateMCPOAuthGrantInput) (*models.MCPOAuthGrant, string, string, error) {
	clientID := strings.TrimSpace(in.ClientID)
	if clientID == "" {
		return nil, "", "", errors.New("client_id is required")
	}
	resource := NormalizeMCPOAuthResource(in.Resource)
	if resource == "" {
		return nil, "", "", errors.New("resource is required")
	}
	scopes, err := rpc.NormalizeScopes(in.Scopes)
	if err != nil {
		return nil, "", "", err
	}
	clientName := validateMCPOAuthClientName(in.ClientName)
	description := strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(description) > mcpOAuthMaxDescLen {
		return nil, "", "", fmt.Errorf("description must be at most %d characters", mcpOAuthMaxDescLen)
	}

	now := time.Now().UTC()
	accessTTL := in.AccessTTL
	if accessTTL <= 0 {
		accessTTL = mcpOAuthDefaultAccessTTL
	}

	var refreshExpiresAt *time.Time
	if !in.NoRefreshExpiry {
		if in.RefreshExpiresAt != nil {
			exp := in.RefreshExpiresAt.UTC()
			if !exp.After(now) {
				return nil, "", "", errors.New("expiration time must be in the future")
			}
			refreshExpiresAt = &exp
		} else {
			exp := now.Add(mcpOAuthDefaultRefreshTTL)
			refreshExpiresAt = &exp
		}
	}

	dataMasking := true
	if in.DataMasking != nil {
		dataMasking = *in.DataMasking
	}

	accessToken := generateMCPOAuthAccessToken()
	refreshToken := generateMCPOAuthRefreshToken()

	grant := models.MCPOAuthGrant{
		ID:               uuid.New().String(),
		ClientID:         clientID,
		ClientName:       clientName,
		Description:      description,
		UserUUID:         in.UserUUID,
		Resource:         resource,
		AccessTokenHash:  HashAPIKey(accessToken),
		RefreshTokenHash: HashAPIKey(refreshToken),
		Scopes:           models.StringArray(scopes),
		DataMasking:      dataMasking,
		Enabled:          true,
		AccessExpiresAt:  now.Add(accessTTL),
		RefreshExpiresAt: refreshExpiresAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	db := dbcore.GetDBInstance()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}
		return tx.Model(&models.MCPOAuthClient{}).Where("client_id = ?", clientID).Updates(map[string]any{
			"last_used_at": &now,
			"updated_at":   now,
		}).Error
	}); err != nil {
		return nil, "", "", err
	}

	return &grant, accessToken, refreshToken, nil
}

func extractBearerToken(authHeader string) (string, bool) {
	const bearerScheme = "Bearer "
	if len(authHeader) < len(bearerScheme) || !strings.EqualFold(authHeader[:len(bearerScheme)], bearerScheme) {
		return "", false
	}
	return strings.TrimSpace(authHeader[len(bearerScheme):]), true
}

// AuthenticateMCPOAuthAccessToken validates a Bearer kmo_at_ token bound to expectedResource.
func AuthenticateMCPOAuthAccessToken(authHeader, clientIP, expectedResource string, recordUsage bool) (*MCPOAuthAuthResult, bool) {
	res, _, err := AuthenticateMCPOAuthAccessTokenChecked(authHeader, clientIP, expectedResource, recordUsage)
	return res, err == nil && res != nil
}

// AuthenticateMCPOAuthAccessTokenChecked validates a Bearer kmo_at_ token bound to expectedResource
// and distinguishes temporary IP rate limiting (ErrMCPOAuthRateLimited with retryAfter seconds)
// from invalid, expired, revoked, or mismatched tokens.
func AuthenticateMCPOAuthAccessTokenChecked(authHeader, clientIP, expectedResource string, recordUsage bool) (*MCPOAuthAuthResult, int, error) {
	rawToken, ok := extractBearerToken(authHeader)
	if !ok || !strings.HasPrefix(rawToken, MCPOAuthAccessTokenPrefix) {
		return nil, 0, ErrMCPOAuthInvalidGrant
	}
	if clientIP != "" {
		if limited, retryAfter := CheckMCPOAuthRateLimit(clientIP); limited {
			if recordUsage && shouldAuditAPIKeyRejection("mcp_oauth_ratelimit", "rate_limited", clientIP, time.Now().UTC()) {
				auditlog.Log(
					clientIP,
					"mcp_oauth_ratelimit",
					fmt.Sprintf("MCP OAuth requests rate-limited: retry_after=%ds", retryAfter),
					"warn",
				)
			}
			return nil, retryAfter, ErrMCPOAuthRateLimited
		}
	}

	db := dbcore.GetDBInstanceIfInitialized()
	if db == nil {
		return nil, 0, ErrMCPOAuthInvalidGrant
	}

	tokenHash := HashAPIKey(rawToken)
	var grant models.MCPOAuthGrant
	if err := db.Where("access_token_hash = ?", tokenHash).First(&grant).Error; err != nil {
		if clientIP != "" {
			RecordMCPOAuthFailure(clientIP)
		}
		return nil, 0, ErrMCPOAuthInvalidGrant
	}

	now := time.Now().UTC()
	rejectReason := ""
	switch {
	case grant.RevokedAt != nil:
		rejectReason = "revoked"
	case !grant.Enabled:
		rejectReason = "disabled"
	case !now.Before(grant.AccessExpiresAt):
		rejectReason = "access_expired"
	case grant.RefreshExpiresAt != nil && !now.Before(*grant.RefreshExpiresAt):
		rejectReason = "refresh_expired"
	case expectedResource != "" && !MCPOAuthResourceMatches(grant.Resource, expectedResource):
		rejectReason = "resource_mismatch"
	}
	if rejectReason != "" {
		if clientIP != "" {
			RecordMCPOAuthFailure(clientIP)
		}
		if recordUsage && shouldAuditAPIKeyRejection(grant.ID, rejectReason, clientIP, now) {
			auditlog.Log(
				clientIP,
				grant.ID,
				fmt.Sprintf("MCP OAuth token rejected: id=%s, client=%q, reason=%s", grant.ID, grant.ClientName, rejectReason),
				"warn",
			)
		}
		return nil, 0, ErrMCPOAuthInvalidGrant
	}

	if recordUsage {
		updates := map[string]any{
			"usage_count":  gorm.Expr("usage_count + ?", 1),
			"last_used_at": &now,
		}
		if ip := strings.TrimSpace(clientIP); ip != "" {
			updates["last_used_ip"] = ip
		}
		_ = db.Model(&models.MCPOAuthGrant{}).Where("id = ?", grant.ID).Updates(updates).Error
	}

	return &MCPOAuthAuthResult{
		ID:          grant.ID,
		ClientID:    grant.ClientID,
		ClientName:  grant.ClientName,
		UserUUID:    grant.UserUUID,
		Resource:    grant.Resource,
		Scopes:      []string(grant.Scopes),
		DataMasking: grant.DataMasking,
	}, 0, nil
}

// RefreshMCPOAuthGrant rotates an OAuth refresh token and revokes the grant on replay detection.
func RefreshMCPOAuthGrant(rawRefreshToken, clientID, expectedResource, clientIP string) (*models.MCPOAuthGrant, string, string, error) {
	rawRefreshToken = strings.TrimSpace(rawRefreshToken)
	if !strings.HasPrefix(rawRefreshToken, MCPOAuthRefreshTokenPrefix) {
		return nil, "", "", ErrMCPOAuthInvalidGrant
	}
	clientID = strings.TrimSpace(clientID)
	expectedResource = NormalizeMCPOAuthResource(expectedResource)
	tokenHash := HashAPIKey(rawRefreshToken)
	now := time.Now().UTC()
	ip := strings.TrimSpace(clientIP)

	db := dbcore.GetDBInstance()
	var (
		replayedGrant *models.MCPOAuthGrant
		rotatedGrant  models.MCPOAuthGrant
		newAccess     string
		newRefresh    string
	)

	err := db.Transaction(func(tx *gorm.DB) error {
		var grant models.MCPOAuthGrant
		err := tx.Where("refresh_token_hash = ?", tokenHash).First(&grant).Error
		if err == nil {
			if grant.RevokedAt != nil || !grant.Enabled {
				return ErrMCPOAuthInvalidGrant
			}
			if grant.RefreshExpiresAt != nil && !now.Before(*grant.RefreshExpiresAt) {
				return ErrMCPOAuthInvalidGrant
			}
			if clientID != "" && grant.ClientID != clientID {
				return ErrMCPOAuthInvalidGrant
			}
			if expectedResource != "" && !MCPOAuthResourceMatches(grant.Resource, expectedResource) {
				return ErrMCPOAuthInvalidGrant
			}

			newAccess = generateMCPOAuthAccessToken()
			newRefresh = generateMCPOAuthRefreshToken()
			newAccessHash := HashAPIKey(newAccess)
			newRefreshHash := HashAPIKey(newRefresh)
			newAccessExpiresAt := now.Add(mcpOAuthDefaultAccessTTL)

			updates := map[string]any{
				"access_token_hash":       newAccessHash,
				"refresh_token_hash":      newRefreshHash,
				"prev_refresh_token_hash": tokenHash,
				"access_expires_at":       newAccessExpiresAt,
				"last_used_at":            &now,
				"updated_at":              now,
			}
			if ip != "" {
				updates["last_used_ip"] = ip
			}

			res := tx.Model(&models.MCPOAuthGrant{}).
				Where("id = ? AND refresh_token_hash = ? AND revoked_at IS NULL", grant.ID, tokenHash).
				Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrMCPOAuthInvalidGrant
			}

			_ = tx.Model(&models.MCPOAuthClient{}).Where("client_id = ?", grant.ClientID).Updates(map[string]any{
				"last_used_at": &now,
				"updated_at":   now,
			}).Error

			grant.AccessTokenHash = newAccessHash
			grant.RefreshTokenHash = newRefreshHash
			grant.PrevRefreshTokenHash = tokenHash
			grant.AccessExpiresAt = newAccessExpiresAt
			grant.LastUsedAt = &now
			if ip != "" {
				grant.LastUsedIP = ip
			}
			grant.UpdatedAt = now
			rotatedGrant = grant
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// Detect refresh token replay against previously rotated hash.
		var prev models.MCPOAuthGrant
		if err := tx.Where("prev_refresh_token_hash = ?", tokenHash).First(&prev).Error; err == nil {
			if err := tx.Model(&models.MCPOAuthGrant{}).Where("id = ?", prev.ID).Updates(map[string]any{
				"revoked_at": &now,
				"enabled":    false,
				"updated_at": now,
			}).Error; err != nil {
				return err
			}
			replayedGrant = &prev
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		return ErrMCPOAuthInvalidGrant
	})
	if err != nil {
		return nil, "", "", err
	}
	if replayedGrant != nil {
		auditlog.Log(
			ip,
			replayedGrant.ID,
			fmt.Sprintf("MCP OAuth refresh token replay detected; grant revoked: id=%s, client_id=%s, client=%q", replayedGrant.ID, replayedGrant.ClientID, replayedGrant.ClientName),
			"warn",
		)
		return nil, "", "", ErrMCPOAuthInvalidGrant
	}
	return &rotatedGrant, newAccess, newRefresh, nil
}

// RevokeMCPOAuthToken revokes the grant matching either an access or refresh token.
func RevokeMCPOAuthToken(rawToken string) error {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil
	}
	tokenHash := HashAPIKey(rawToken)
	now := time.Now().UTC()
	db := dbcore.GetDBInstance()
	return db.Model(&models.MCPOAuthGrant{}).
		Where("(access_token_hash = ? OR refresh_token_hash = ?) AND revoked_at IS NULL", tokenHash, tokenHash).
		Updates(map[string]any{
			"revoked_at": &now,
			"enabled":    false,
			"updated_at": now,
		}).Error
}

// ListMCPOAuthGrants returns all non-revoked MCP OAuth grants ordered newest first.
func ListMCPOAuthGrants() ([]models.MCPOAuthGrant, error) {
	db := dbcore.GetDBInstance()
	var grants []models.MCPOAuthGrant
	if err := db.Where("revoked_at IS NULL").Order("created_at desc").Find(&grants).Error; err != nil {
		return nil, err
	}
	return grants, nil
}

// GetMCPOAuthGrantByID returns a non-revoked MCP OAuth grant by ID.
func GetMCPOAuthGrantByID(id string) (*models.MCPOAuthGrant, error) {
	db := dbcore.GetDBInstance()
	var grant models.MCPOAuthGrant
	if err := db.Where("id = ? AND revoked_at IS NULL", id).First(&grant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMCPOAuthGrantNotFound
		}
		return nil, err
	}
	return &grant, nil
}

// UpdateMCPOAuthGrant updates mutable settings of an active MCP OAuth grant.
func UpdateMCPOAuthGrant(id string, in UpdateMCPOAuthGrantInput) (*models.MCPOAuthGrant, error) {
	db := dbcore.GetDBInstance()
	var grant models.MCPOAuthGrant
	if err := db.Where("id = ? AND revoked_at IS NULL", id).First(&grant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMCPOAuthGrantNotFound
		}
		return nil, err
	}

	updates := map[string]any{
		"updated_at": time.Now().UTC(),
	}
	if in.Name != nil || in.Description != nil {
		nextName := grant.ClientName
		if in.Name != nil {
			nextName = *in.Name
		}
		nextDesc := grant.Description
		if in.Description != nil {
			nextDesc = *in.Description
		}
		cleanName, cleanDesc, err := validateMCPOAuthGrantNameAndDesc(nextName, nextDesc)
		if err != nil {
			return nil, err
		}
		if in.Name != nil {
			updates["client_name"] = cleanName
		}
		if in.Description != nil {
			updates["description"] = cleanDesc
		}
	}
	if in.Scopes != nil {
		scopes, err := rpc.NormalizeScopes(*in.Scopes)
		if err != nil {
			return nil, err
		}
		updates["scopes"] = models.StringArray(scopes)
	}
	if in.DataMasking != nil {
		updates["data_masking"] = *in.DataMasking
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}
	if in.ClearExpiration {
		updates["refresh_expires_at"] = nil
	} else if in.ExpiresAt != nil {
		exp := in.ExpiresAt.UTC()
		if !exp.After(time.Now().UTC()) {
			return nil, errors.New("expiration time must be in the future")
		}
		updates["refresh_expires_at"] = &exp
	}

	if err := db.Model(&models.MCPOAuthGrant{}).Where("id = ? AND revoked_at IS NULL", id).Updates(updates).Error; err != nil {
		return nil, err
	}
	return GetMCPOAuthGrantByID(id)
}

// DeleteMCPOAuthGrant permanently deletes an MCP OAuth grant so its tokens stop working immediately.
func DeleteMCPOAuthGrant(id string) error {
	db := dbcore.GetDBInstance()
	res := db.Where("id = ?", id).Delete(&models.MCPOAuthGrant{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrMCPOAuthGrantNotFound
	}
	return nil
}
