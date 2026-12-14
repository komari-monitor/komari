package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
	"github.com/pquerna/otp/totp"
)

func TestMain(m *testing.M) {
	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = "file:web_api_admin_test?mode=memory&cache=shared"
	db := dbcore.GetDBInstance()
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	os.Exit(m.Run())
}

func resetAdminSecurityDB(t *testing.T) {
	t.Helper()
	accounts.ResetAllSecurityRateLimits()
	accounts.RevokeAllStepUps()
	db := dbcore.GetDBInstance()
	for _, m := range []any{
		&models.User{},
		&models.Session{},
		&models.TwoFactorRecoveryCode{},
		&models.APIKey{},
	} {
		if err := db.Where("1 = 1").Delete(m).Error; err != nil {
			t.Fatalf("reset %T: %v", m, err)
		}
	}
}

func setupAdminSecurityRouter(userUUID string, isAPIKey bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if isAPIKey {
			p := rpc.NewScopedAPIKeyPrincipal("k1", "Test Key", []string{rpc.ScopeFullAdmin})
			api.SetPrincipal(c, p)
			c.Set("role", api.RoleAdmin)
			c.Set("api_key", p.APIKeyID)
			c.Set("uuid", p.APIKeyID)
		} else {
			p := rpc.NewUserPrincipal(userUUID)
			api.SetPrincipal(c, p)
			c.Set("role", api.RoleAdmin)
			c.Set("uuid", userUUID)
		}
		c.Next()
	})
	g := r.Group("/api/admin", api.RequireRole(api.RoleAdmin))
	twoFactor := g.Group("/2fa", api.RequireUserSession())
	{
		twoFactor.GET("/status", Get2FAStatus)
		twoFactor.POST("/setup", Setup2FA)
		twoFactor.POST("/enable", Enable2FA)
		twoFactor.POST("/verify", Verify2FAStepUp)
		twoFactor.DELETE("/verify", Revoke2FAStepUp)
		twoFactor.POST("/recovery-codes/regenerate", api.RequireSensitive2FA(), Regenerate2FARecoveryCodes)
		twoFactor.POST("/disable", api.RequireStrictSensitive2FA(true), Disable2FA)
	}
	apiKeys := g.Group("/api-keys", api.RequireUserSession())
	{
		apiKeys.GET("", ListAPIKeys)
		apiKeys.POST("", api.RequireSensitive2FA(), CreateAPIKey)
		apiKeys.PATCH("/:id", UpdateAPIKey)
		apiKeys.POST("/:id/rotate", api.RequireSensitive2FA(), RotateAPIKey)
		apiKeys.DELETE("/:id", DeleteAPIKey)
	}
	return r
}

func performJSON(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestTwoFactorAndAPIKeyHTTPHandlers(t *testing.T) {
	resetAdminSecurityDB(t)
	user, err := accounts.CreateAccount("admin-http", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	// API Key principals must be rejected from 2FA & API key management routes.
	apiRouter := setupAdminSecurityRouter(user.UUID, true)
	if w := performJSON(apiRouter, http.MethodGet, "/api/admin/api-keys", nil); w.Code != http.StatusForbidden {
		t.Fatalf("GET /api/admin/api-keys as API key = %d, want 403", w.Code)
	}
	if w := performJSON(apiRouter, http.MethodGet, "/api/admin/2fa/status", nil); w.Code != http.StatusForbidden {
		t.Fatalf("GET /api/admin/2fa/status as API key = %d, want 403", w.Code)
	}

	r := setupAdminSecurityRouter(user.UUID, false)

	// 1. Setup 2FA
	wSetup := performJSON(r, http.MethodPost, "/api/admin/2fa/setup", nil)
	if wSetup.Code != http.StatusOK {
		t.Fatalf("POST /2fa/setup = %d: %s", wSetup.Code, wSetup.Body.String())
	}
	var setupResp struct {
		Data accounts.TwoFactorSetupResult `json:"data"`
	}
	if err := json.Unmarshal(wSetup.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup: %v", err)
	}

	totpCode, err := totp.GenerateCode(setupResp.Data.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}

	// 2. Enable 2FA -> returns 10 recovery codes
	wEnable := performJSON(r, http.MethodPost, "/api/admin/2fa/enable", map[string]any{
		"setup_token": setupResp.Data.SetupToken,
		"code":        totpCode,
	})
	if wEnable.Code != http.StatusOK {
		t.Fatalf("POST /2fa/enable = %d: %s", wEnable.Code, wEnable.Body.String())
	}
	var enableResp struct {
		Data struct {
			RecoveryCodes []string `json:"recovery_codes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wEnable.Body.Bytes(), &enableResp); err != nil || len(enableResp.Data.RecoveryCodes) != 10 {
		t.Fatalf("unexpected enable response: %v, codes=%d", err, len(enableResp.Data.RecoveryCodes))
	}

	// 3. Create API Key requires 2FA now that 2FA is enabled
	wCreateNo2FA := performJSON(r, http.MethodPost, "/api/admin/api-keys", map[string]any{
		"name":   "CI Key",
		"scopes": []string{rpc.ScopeNodesRead},
	})
	if wCreateNo2FA.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api-keys without 2FA = %d, want 401", wCreateNo2FA.Code)
	}

	wCreate := performJSON(r, http.MethodPost, "/api/admin/api-keys", map[string]any{
		"name":            "CI Key",
		"description":     "Read nodes",
		"scopes":          []string{rpc.ScopeNodesRead},
		"allowed_ips":     []string{"10.0.0.0/8"},
		"expires_in_days": 30,
		"2fa_code":        totpCode,
	})
	if wCreate.Code != http.StatusOK {
		t.Fatalf("POST /api-keys with 2FA = %d: %s", wCreate.Code, wCreate.Body.String())
	}
	var createResp struct {
		Data struct {
			APIKey apiKeyDTO `json:"api_key"`
			Secret string    `json:"secret"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wCreate.Body.Bytes(), &createResp); err != nil || createResp.Data.Secret == "" {
		t.Fatalf("unexpected create response: %v", err)
	}
	keyID := createResp.Data.APIKey.ID

	// 4. List API Keys returns masked key without plaintext secret
	wList := performJSON(r, http.MethodGet, "/api/admin/api-keys", nil)
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /api-keys = %d", wList.Code)
	}
	if bytes.Contains(wList.Body.Bytes(), []byte(createResp.Data.Secret)) {
		t.Fatal("GET /api-keys leaked raw API key secret")
	}

	// 5. Updating metadata without changing scopes succeeds without 2FA; changing scopes requires 2FA
	disabled := false
	wPatchMeta := performJSON(r, http.MethodPatch, "/api/admin/api-keys/"+keyID, map[string]any{
		"enabled": &disabled,
	})
	if wPatchMeta.Code != http.StatusOK {
		t.Fatalf("PATCH /api-keys/:id metadata = %d: %s", wPatchMeta.Code, wPatchMeta.Body.String())
	}

	wPatchScopeNo2FA := performJSON(r, http.MethodPatch, "/api/admin/api-keys/"+keyID, map[string]any{
		"scopes": []string{rpc.ScopeNodesWrite},
	})
	if wPatchScopeNo2FA.Code != http.StatusUnauthorized {
		t.Fatalf("PATCH /api-keys/:id scope change without 2FA = %d, want 401", wPatchScopeNo2FA.Code)
	}

	wPatchScopeWith2FA := performJSON(r, http.MethodPatch, "/api/admin/api-keys/"+keyID, map[string]any{
		"scopes":   []string{rpc.ScopeNodesWrite},
		"2fa_code": totpCode,
	})
	if wPatchScopeWith2FA.Code != http.StatusOK {
		t.Fatalf("PATCH /api-keys/:id scope change with 2FA = %d: %s", wPatchScopeWith2FA.Code, wPatchScopeWith2FA.Body.String())
	}

	// 6. Rotate API Key
	wRotate := performJSON(r, http.MethodPost, "/api/admin/api-keys/"+keyID+"/rotate", map[string]any{
		"2fa_code": totpCode,
	})
	if wRotate.Code != http.StatusOK {
		t.Fatalf("POST /api-keys/:id/rotate = %d: %s", wRotate.Code, wRotate.Body.String())
	}

	// 7. Delete API Key
	wDel := performJSON(r, http.MethodDelete, "/api/admin/api-keys/"+keyID, nil)
	if wDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api-keys/:id = %d: %s", wDel.Code, wDel.Body.String())
	}

	// 8. Regenerate recovery codes (TOTP required, recovery code rejected)
	wRegenWithRecovery := performJSON(r, http.MethodPost, "/api/admin/2fa/recovery-codes/regenerate", map[string]any{
		"recovery_code": enableResp.Data.RecoveryCodes[0],
	})
	if wRegenWithRecovery.Code != http.StatusUnauthorized {
		t.Fatalf("regenerate with recovery code = %d, want 401", wRegenWithRecovery.Code)
	}

	wRegen := performJSON(r, http.MethodPost, "/api/admin/2fa/recovery-codes/regenerate", map[string]any{
		"2fa_code": totpCode,
	})
	if wRegen.Code != http.StatusOK {
		t.Fatalf("regenerate with TOTP = %d: %s", wRegen.Code, wRegen.Body.String())
	}
	var regenResp struct {
		Data struct {
			RecoveryCodes []string `json:"recovery_codes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wRegen.Body.Bytes(), &regenResp); err != nil || len(regenResp.Data.RecoveryCodes) != 10 {
		t.Fatalf("unexpected regenerate response: %v", err)
	}

	// 9. Disable 2FA using one of the new recovery codes
	wDisable := performJSON(r, http.MethodPost, "/api/admin/2fa/disable", map[string]any{
		"recovery_code": regenResp.Data.RecoveryCodes[0],
	})
	if wDisable.Code != http.StatusOK {
		t.Fatalf("POST /2fa/disable with recovery code = %d: %s", wDisable.Code, wDisable.Body.String())
	}
}

func TestTwoFactorStepUpFlowAndIPBinding(t *testing.T) {
	resetAdminSecurityDB(t)
	user, err := accounts.CreateAccount("stepup-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	sessToken, err := accounts.CreateSession(user.UUID, 3600, "test-browser", "198.51.100.10", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	setup, err := accounts.Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}
	code, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	if _, err := accounts.Confirm2FASetup(user.UUID, setup.SetupToken, code); err != nil {
		t.Fatalf("Confirm2FASetup: %v", err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		p := rpc.NewUserPrincipal(user.UUID)
		api.SetPrincipal(c, p)
		c.Set("role", api.RoleAdmin)
		c.Set("uuid", user.UUID)
		c.Set("session", sessToken)
		c.Next()
	})
	g := r.Group("/api/admin", api.RequireRole(api.RoleAdmin))
	twoFactor := g.Group("/2fa", api.RequireUserSession())
	{
		twoFactor.GET("/status", Get2FAStatus)
		twoFactor.POST("/verify", Verify2FAStepUp)
		twoFactor.DELETE("/verify", Revoke2FAStepUp)
		twoFactor.POST("/disable", api.RequireStrictSensitive2FA(true), Disable2FA)
	}
	apiKeys := g.Group("/api-keys", api.RequireUserSession())
	{
		apiKeys.POST("", api.RequireSensitive2FA(), CreateAPIKey)
	}

	callFromIP := func(method, path, ip string, body any) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.RemoteAddr = ip
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Verify step-up from 198.51.100.10
	wVerify := callFromIP(http.MethodPost, "/api/admin/2fa/verify", "198.51.100.10:12345", map[string]any{
		"code": code,
	})
	if wVerify.Code != http.StatusOK {
		t.Fatalf("POST /2fa/verify = %d: %s", wVerify.Code, wVerify.Body.String())
	}

	// 2. Status returns step_up_expires_at from same IP
	wStatus := callFromIP(http.MethodGet, "/api/admin/2fa/status", "198.51.100.10:12346", nil)
	if wStatus.Code != http.StatusOK {
		t.Fatalf("GET /2fa/status = %d", wStatus.Code)
	}
	var statusResp struct {
		Data accounts.TwoFactorStatus `json:"data"`
	}
	if err := json.Unmarshal(wStatus.Body.Bytes(), &statusResp); err != nil || statusResp.Data.StepUpExpiresAt == nil {
		t.Fatalf("expected step_up_expires_at in status: %s", wStatus.Body.String())
	}

	// 3. Create API Key without 2fa_code from same IP succeeds via step-up
	wCreateSameIP := callFromIP(http.MethodPost, "/api/admin/api-keys", "198.51.100.10:22222", map[string]any{
		"name":   "StepUp Key",
		"scopes": []string{rpc.ScopeNodesRead},
	})
	if wCreateSameIP.Code != http.StatusOK {
		t.Fatalf("POST /api-keys via step-up same IP = %d: %s", wCreateSameIP.Code, wCreateSameIP.Body.String())
	}

	// 4. Create API Key without 2fa_code from DIFFERENT IP fails (401)
	wCreateDiffIP := callFromIP(http.MethodPost, "/api/admin/api-keys", "203.0.113.50:22222", map[string]any{
		"name":   "Hijacked IP Key",
		"scopes": []string{rpc.ScopeNodesRead},
	})
	if wCreateDiffIP.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api-keys via step-up different IP = %d, want 401", wCreateDiffIP.Code)
	}

	// 5. Disable 2FA strictly refuses step-up even from the same IP
	wDisableNoCode := callFromIP(http.MethodPost, "/api/admin/2fa/disable", "198.51.100.10:22222", nil)
	if wDisableNoCode.Code != http.StatusUnauthorized {
		t.Fatalf("POST /2fa/disable without fresh code = %d, want 401", wDisableNoCode.Code)
	}

	// 6. Explicitly revoking step-up locks the elevation immediately
	wLock := callFromIP(http.MethodDelete, "/api/admin/2fa/verify", "198.51.100.10:22222", nil)
	if wLock.Code != http.StatusOK {
		t.Fatalf("DELETE /2fa/verify = %d", wLock.Code)
	}
	wAfterLock := callFromIP(http.MethodPost, "/api/admin/api-keys", "198.51.100.10:22222", map[string]any{
		"name":   "Locked Key",
		"scopes": []string{rpc.ScopeNodesRead},
	})
	if wAfterLock.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api-keys after step-up lock = %d, want 401", wAfterLock.Code)
	}
}

func TestAPIKeyDataMaskingUpdateRequires2FA(t *testing.T) {
	resetAdminSecurityDB(t)

	user, err := accounts.CreateAccount("mask-2fa-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	setup, err := accounts.Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}
	totpCode, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	if _, err := accounts.Confirm2FASetup(user.UUID, setup.SetupToken, totpCode); err != nil {
		t.Fatalf("Confirm2FASetup: %v", err)
	}
	created, _, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID:    user.UUID,
		Name:        "Masked Key",
		Scopes:      []string{rpc.ScopeNodesRead},
		DataMasking: true,
	})
	if err != nil || !created.DataMasking {
		t.Fatalf("CreateAPIKey masked failed: %v, data_masking=%v", err, created.DataMasking)
	}

	r := setupAdminSecurityRouter(user.UUID, false)
	call := func(method, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.10:22222"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	maskedFalse := false
	wUnmaskNo2FA := call(http.MethodPatch, "/api/admin/api-keys/"+created.ID, map[string]any{
		"data_masking": &maskedFalse,
	})
	if wUnmaskNo2FA.Code != http.StatusUnauthorized {
		t.Fatalf("disabling data_masking without 2FA = %d, want 401", wUnmaskNo2FA.Code)
	}
	// Pass a valid 2FA code (if Confirm2FASetup burned current slot, compute fresh recovery or step-up won't collide; Verify2FA handles TOTP step).
	// Wait: Confirm2FASetup only verifies setup; API keys call Verify2FA independently or let's allow step-up if Confirm didn't set replay.
	wUnmaskWith2FA := call(http.MethodPatch, "/api/admin/api-keys/"+created.ID, map[string]any{
		"data_masking": &maskedFalse,
		"2fa_code":     totpCode,
	})
	if wUnmaskWith2FA.Code != http.StatusOK {
		t.Fatalf("disabling data_masking with 2FA = %d: %s", wUnmaskWith2FA.Code, wUnmaskWith2FA.Body.String())
	}
}
