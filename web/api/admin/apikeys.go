package admin

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
)

type apiKeyDTO struct {
	ID          string     `json:"id"`
	UserUUID    string     `json:"user_uuid"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	KeyPrefix   string     `json:"key_prefix"`
	KeyLast4    string     `json:"key_last4"`
	MaskedKey   string     `json:"masked_key"`
	Scopes      []string   `json:"scopes"`
	AllowedIPs  []string   `json:"allowed_ips"`
	DataMasking bool       `json:"data_masking"`
	Enabled     bool       `json:"enabled"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP  string     `json:"last_used_ip"`
	UsageCount  int64      `json:"usage_count"`
	IsLegacy    bool       `json:"is_legacy"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func toAPIKeyDTO(k *models.APIKey) apiKeyDTO {
	status := "active"
	if !k.Enabled {
		status = "disabled"
	} else if k.ExpiresAt != nil && !time.Now().UTC().Before(*k.ExpiresAt) {
		status = "expired"
	}
	scopes := []string(k.Scopes)
	if scopes == nil {
		scopes = []string{}
	}
	allowedIPs := []string(k.AllowedIPs)
	if allowedIPs == nil {
		allowedIPs = []string{}
	}
	return apiKeyDTO{
		ID:          k.ID,
		UserUUID:    k.UserUUID,
		Name:        k.Name,
		Description: k.Description,
		KeyPrefix:   k.KeyPrefix,
		KeyLast4:    k.KeyLast4,
		MaskedKey:   k.KeyPrefix + "••••" + k.KeyLast4,
		Scopes:      scopes,
		AllowedIPs:  allowedIPs,
		DataMasking: k.DataMasking,
		Enabled:     k.Enabled,
		Status:      status,
		ExpiresAt:   k.ExpiresAt,
		LastUsedAt:  k.LastUsedAt,
		LastUsedIP:  k.LastUsedIP,
		UsageCount:  k.UsageCount,
		IsLegacy:    k.IsLegacy,
		CreatedAt:   k.CreatedAt,
		UpdatedAt:   k.UpdatedAt,
	}
}

func parseAPIKeyExpiration(expiresInDays *int, expiresAtRaw *string, clear bool) (*time.Time, bool, error) {
	if clear {
		return nil, true, nil
	}
	if expiresAtRaw != nil {
		trimmed := strings.TrimSpace(*expiresAtRaw)
		if trimmed == "" {
			return nil, true, nil
		}
		parsed, err := time.Parse(time.RFC3339Nano, trimmed)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, trimmed)
			if err != nil {
				return nil, false, fmt.Errorf("invalid expires_at timestamp: %w", err)
			}
		}
		utc := parsed.UTC()
		return &utc, false, nil
	}
	if expiresInDays != nil {
		if *expiresInDays <= 0 {
			return nil, true, nil
		}
		exp := time.Now().UTC().Add(time.Duration(*expiresInDays) * 24 * time.Hour)
		return &exp, false, nil
	}
	return nil, false, nil
}

func ListAPIKeys(c *gin.Context) {
	keys, err := accounts.ListAPIKeys()
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to list API keys: "+err.Error())
		return
	}
	dtos := make([]apiKeyDTO, 0, len(keys))
	for i := range keys {
		dtos = append(dtos, toAPIKeyDTO(&keys[i]))
	}
	api.RespondSuccess(c, gin.H{
		"keys":   dtos,
		"scopes": rpc.AllScopes(),
	})
}

func CreateAPIKey(c *gin.Context) {
	var req struct {
		Name          string   `json:"name"`
		Description   string   `json:"description"`
		Scopes        []string `json:"scopes"`
		AllowedIPs    []string `json:"allowed_ips"`
		DataMasking   *bool    `json:"data_masking"`
		ExpiresInDays *int     `json:"expires_in_days"`
		ExpiresAt     *string  `json:"expires_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}

	exp, _, err := parseAPIKeyExpiration(req.ExpiresInDays, req.ExpiresAt, false)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	userUUID := c.GetString("uuid")
	created, rawSecret, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID:    userUUID,
		Name:        req.Name,
		Description: req.Description,
		Scopes:      req.Scopes,
		AllowedIPs:  req.AllowedIPs,
		DataMasking: req.DataMasking,
		ExpiresAt:   exp,
	})
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	auditlog.Log(
		c.ClientIP(),
		userUUID,
		fmt.Sprintf("Create API key: id=%s, name=%q, prefix=%s, scopes=%v, data_masking=%t", created.ID, created.Name, created.KeyPrefix, []string(created.Scopes), created.DataMasking),
		"warn",
	)
	api.RespondSuccessMessage(c, "API key created", gin.H{
		"api_key": toAPIKeyDTO(created),
		"secret":  rawSecret,
	})
}

func UpdateAPIKey(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		api.RespondError(c, http.StatusBadRequest, "API key ID is required")
		return
	}

	var req struct {
		Name            *string   `json:"name"`
		Description     *string   `json:"description"`
		Scopes          *[]string `json:"scopes"`
		AllowedIPs      *[]string `json:"allowed_ips"`
		DataMasking     *bool     `json:"data_masking"`
		Enabled         *bool     `json:"enabled"`
		ExpiresInDays   *int      `json:"expires_in_days"`
		ExpiresAt       *string   `json:"expires_at"`
		ClearExpiration bool      `json:"clear_expiration"`
		TwoFa           string    `json:"2fa_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}

	existing, err := accounts.GetAPIKeyByID(id)
	if err != nil {
		if errors.Is(err, accounts.ErrAPIKeyNotFound) {
			api.RespondError(c, http.StatusNotFound, err.Error())
			return
		}
		api.RespondError(c, http.StatusInternalServerError, "Failed to load API key: "+err.Error())
		return
	}

	var normalizedScopes *[]string
	require2FA := false
	if req.Scopes != nil {
		ns, err := rpc.NormalizeScopes(*req.Scopes)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		normalizedScopes = &ns
		if !slices.Equal(ns, []string(existing.Scopes)) {
			require2FA = true
		}
	}
	if req.DataMasking != nil && existing.DataMasking && !*req.DataMasking {
		require2FA = true
	}
	if require2FA {
		if req.TwoFa != "" {
			c.Set("2fa_code", req.TwoFa)
		}
		if _, err := api.VerifySensitive2FAWithOpts(c, api.Sensitive2FAOptions{AllowStepUp: true}); err != nil {
			api.RespondSensitive2FAError(c, err)
			return
		}
	}

	exp, clearExp, err := parseAPIKeyExpiration(req.ExpiresInDays, req.ExpiresAt, req.ClearExpiration)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	updated, err := accounts.UpdateAPIKey(id, accounts.UpdateAPIKeyInput{
		Name:            req.Name,
		Description:     req.Description,
		Scopes:          normalizedScopes,
		AllowedIPs:      req.AllowedIPs,
		DataMasking:     req.DataMasking,
		Enabled:         req.Enabled,
		ExpiresAt:       exp,
		ClearExpiration: clearExp,
	})
	if err != nil {
		if errors.Is(err, accounts.ErrAPIKeyNotFound) {
			api.RespondError(c, http.StatusNotFound, err.Error())
			return
		}
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	changes := make([]string, 0, 5)
	if existing.Name != updated.Name {
		changes = append(changes, fmt.Sprintf("name: %q -> %q", existing.Name, updated.Name))
	}
	if existing.Enabled != updated.Enabled {
		changes = append(changes, fmt.Sprintf("enabled: %t -> %t", existing.Enabled, updated.Enabled))
	}
	if existing.DataMasking != updated.DataMasking {
		changes = append(changes, fmt.Sprintf("data_masking: %t -> %t", existing.DataMasking, updated.DataMasking))
	}
	if !slices.Equal([]string(existing.Scopes), []string(updated.Scopes)) {
		changes = append(changes, fmt.Sprintf("scopes: %v -> %v", []string(existing.Scopes), []string(updated.Scopes)))
	}
	if !slices.Equal([]string(existing.AllowedIPs), []string(updated.AllowedIPs)) {
		changes = append(changes, fmt.Sprintf("allowed_ips: %v -> %v", []string(existing.AllowedIPs), []string(updated.AllowedIPs)))
	}
	if req.ClearExpiration || req.ExpiresAt != nil || req.ExpiresInDays != nil {
		changes = append(changes, fmt.Sprintf("expires_at: %v -> %v", existing.ExpiresAt, updated.ExpiresAt))
	}
	auditlog.Log(
		c.ClientIP(),
		c.GetString("uuid"),
		auditlog.JoinLines(fmt.Sprintf("Update API key: id=%s, name=%q", updated.ID, updated.Name), changes...),
		"warn",
	)
	api.RespondSuccess(c, gin.H{"api_key": toAPIKeyDTO(updated)})
}

func RotateAPIKey(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		api.RespondError(c, http.StatusBadRequest, "API key ID is required")
		return
	}

	var req struct {
		ExpiresInDays   *int    `json:"expires_in_days"`
		ExpiresAt       *string `json:"expires_at"`
		ClearExpiration bool    `json:"clear_expiration"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}
	}

	exp, clearExp, err := parseAPIKeyExpiration(req.ExpiresInDays, req.ExpiresAt, req.ClearExpiration)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	updated, rawSecret, err := accounts.RotateAPIKey(id, exp, clearExp)
	if err != nil {
		if errors.Is(err, accounts.ErrAPIKeyNotFound) {
			api.RespondError(c, http.StatusNotFound, err.Error())
			return
		}
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	auditlog.Log(
		c.ClientIP(),
		c.GetString("uuid"),
		fmt.Sprintf("Rotate API key: id=%s, name=%q, prefix=%s", updated.ID, updated.Name, updated.KeyPrefix),
		"warn",
	)
	api.RespondSuccessMessage(c, "API key rotated", gin.H{
		"api_key": toAPIKeyDTO(updated),
		"secret":  rawSecret,
	})
}

func DeleteAPIKey(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		api.RespondError(c, http.StatusBadRequest, "API key ID is required")
		return
	}

	existing, err := accounts.GetAPIKeyByID(id)
	if err != nil {
		if errors.Is(err, accounts.ErrAPIKeyNotFound) {
			api.RespondError(c, http.StatusNotFound, err.Error())
			return
		}
		api.RespondError(c, http.StatusInternalServerError, "Failed to load API key: "+err.Error())
		return
	}

	if err := accounts.DeleteAPIKey(id); err != nil {
		if errors.Is(err, accounts.ErrAPIKeyNotFound) {
			api.RespondError(c, http.StatusNotFound, err.Error())
			return
		}
		api.RespondError(c, http.StatusInternalServerError, "Failed to delete API key: "+err.Error())
		return
	}

	auditlog.Log(
		c.ClientIP(),
		c.GetString("uuid"),
		fmt.Sprintf("Delete API key: id=%s, name=%q, prefix=%s", existing.ID, existing.Name, existing.KeyPrefix),
		"warn",
	)
	api.RespondSuccess(c, nil)
}
