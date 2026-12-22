package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
	"github.com/komari-monitor/komari/web/api/admin"
	jsonRpc "github.com/komari-monitor/komari/web/rpc/jsonrpc"
	"github.com/komari-monitor/komari/web/security"
)

func setupOAuthTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	for _, m := range []any{
		&models.User{},
		&models.Session{},
		&models.APIKey{},
		&models.MCPOAuthClient{},
		&models.MCPOAuthGrant{},
		&models.Client{},
		&models.Log{},
	} {
		if err := db.Where("1 = 1").Delete(m).Error; err != nil {
			t.Fatalf("clean %T: %v", m, err)
		}
	}
	accounts.ResetAllSecurityRateLimits()
	accounts.RevokeAllStepUps()
	resetOAuthInMemoryState()

	if err := config.Set(config.MCPEnabledKey, true); err != nil {
		t.Fatalf("enable mcp: %v", err)
	}
	t.Cleanup(func() {
		_ = config.Set(config.MCPEnabledKey, false)
	})

	r := gin.New()
	r.Use(api.IdentityMiddleware())
	r.Use(api.PrivateSiteMiddleware())

	r.GET("/.well-known/oauth-protected-resource", HandleProtectedResourceMetadata)
	r.GET("/.well-known/oauth-protected-resource/api/mcp", HandleProtectedResourceMetadata)
	r.GET("/.well-known/oauth-authorization-server", HandleAuthorizationServerMetadata)
	r.GET("/.well-known/oauth-authorization-server/api/mcp", HandleAuthorizationServerMetadata)
	r.GET("/.well-known/openid-configuration", HandleAuthorizationServerMetadata)
	r.GET("/.well-known/openid-configuration/api/mcp", HandleAuthorizationServerMetadata)
	r.POST("/api/mcp/oauth/register", HandleOAuthRegister)
	r.GET("/api/mcp/oauth/authorize", HandleOAuthAuthorize)
	r.GET("/api/mcp/oauth/authorize/info", HandleOAuthAuthorizeInfo)
	r.POST("/api/mcp/oauth/decision", HandleOAuthDecision)
	r.POST("/api/mcp/oauth/token", HandleOAuthToken)
	r.POST("/api/mcp/oauth/revoke", HandleOAuthRevoke)

	r.GET("/api/mcp", HandleHTTP)
	r.POST("/api/mcp", HandleHTTP)
	r.DELETE("/api/mcp", HandleHTTP)

	adminGroup := r.Group("/api/admin", api.RequireRole(api.RoleAdmin))
	adminGroup.GET("/client/list", jsonRpc.Bind("admin:listClients", jsonRpc.WithRaw()))
	apiKeys := adminGroup.Group("/api-keys", api.RequireUserSession())
	{
		apiKeys.GET("", admin.ListAPIKeys)
		apiKeys.POST("", api.RequireSensitive2FA(), admin.CreateAPIKey)
		apiKeys.PATCH("/:id", admin.UpdateAPIKey)
		apiKeys.POST("/:id/rotate", api.RequireSensitive2FA(), admin.RotateAPIKey)
		apiKeys.DELETE("/:id", admin.DeleteAPIKey)
	}
	return r
}

func makePKCEPair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func doReq(r *gin.Engine, method, target string, body string, contentType string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	req.RemoteAddr = "192.0.2.50:23456"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doJSONReq(r *gin.Engine, method, target string, payload any, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var raw bytes.Buffer
	if payload != nil {
		_ = json.NewEncoder(&raw).Encode(payload)
	}
	return doReq(r, method, target, raw.String(), "application/json", headers, cookies...)
}

func TestMCPOAuthDisabledGating(t *testing.T) {
	r := setupOAuthTestRouter(t)
	user, err := accounts.CreateAccount("oauth-gate-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	client, err := accounts.CreateMCPOAuthClient("Claude", []string{"https://claude.ai/api/mcp/auth_callback"})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	_, accessToken, _, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   client.ClientID,
		ClientName: client.ClientName,
		UserUUID:   user.UUID,
		Resource:   "http://panel.test:8080/api/mcp",
		Scopes:     []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create grant: %v", err)
	}

	if err := config.Set(config.MCPEnabledKey, false); err != nil {
		t.Fatalf("disable mcp: %v", err)
	}

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/api/mcp",
		"/.well-known/oauth-authorization-server",
	} {
		w := doReq(r, http.MethodGet, "http://panel.test:8080"+path, "", "", nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s when disabled = %d, want 404", path, w.Code)
		}
	}

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/mcp/oauth/register", `{}`},
		{http.MethodGet, "/api/mcp/oauth/authorize", ""},
		{http.MethodGet, "/api/mcp/oauth/authorize/info", ""},
		{http.MethodPost, "/api/mcp/oauth/decision", `{}`},
		{http.MethodPost, "/api/mcp/oauth/token", "grant_type=refresh_token"},
		{http.MethodPost, "/api/mcp/oauth/revoke", "token=abc"},
	} {
		w := doReq(r, tc.method, "http://panel.test:8080"+tc.path, tc.body, "application/json", nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s when disabled = %d, want 403", tc.method, tc.path, w.Code)
		}
	}

	wMCP := doJSONReq(r, http.MethodPost, "http://panel.test:8080/api/mcp",
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"},
		map[string]string{"Authorization": "Bearer " + accessToken},
	)
	if wMCP.Code != http.StatusForbidden {
		t.Fatalf("POST /api/mcp with OAuth token when disabled = %d, want 403", wMCP.Code)
	}
}

func TestMCPOAuthFullFlowScopeMaskingIsolationAndReplayProtection(t *testing.T) {
	r := setupOAuthTestRouter(t)
	_ = config.Set(config.PrivateSiteKey, true)
	t.Cleanup(func() { _ = config.Set(config.PrivateSiteKey, false) })

	user, err := accounts.CreateAccount("oauth-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	sessionToken, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "192.0.2.50", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionCookie := &http.Cookie{Name: "session_token", Value: sessionToken}

	if err := dbcore.GetDBInstance().Create(&models.Client{
		UUID:   "node-oauth-1",
		Token:  "agent-secret-oauth-999",
		Name:   "Edge Node",
		IPv4:   "198.51.100.42",
		Remark: "password=supersecret",
	}).Error; err != nil {
		t.Fatalf("insert test client: %v", err)
	}

	baseURL := "http://panel.test:8080"
	const resourceURL = "http://panel.test:8080/api/mcp"

	// 1. Unauthenticated MCP request returns 401 with resource_metadata challenge.
	wUnauth := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	}, nil)
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /api/mcp = %d, want 401", wUnauth.Code)
	}
	wwwAuth := wUnauth.Header().Get("WWW-Authenticate")
	wantMetaURL := baseURL + "/.well-known/oauth-protected-resource/api/mcp"
	if !strings.Contains(wwwAuth, `resource_metadata="`+wantMetaURL+`"`) {
		t.Fatalf("WWW-Authenticate = %q, missing resource_metadata %q", wwwAuth, wantMetaURL)
	}

	// 2. Metadata endpoints work even under private_site=true and honor forwarded headers.
	wPRM := doReq(r, http.MethodGet, baseURL+"/.well-known/oauth-protected-resource/api/mcp", "", "", nil)
	if wPRM.Code != http.StatusOK {
		t.Fatalf("GET protected-resource metadata = %d: %s", wPRM.Code, wPRM.Body.String())
	}
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(wPRM.Body.Bytes(), &prm); err != nil {
		t.Fatalf("decode PRM: %v", err)
	}
	if prm.Resource != resourceURL || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != baseURL {
		t.Fatalf("unexpected PRM: %+v", prm)
	}
	if len(prm.ScopesSupported) == 0 {
		t.Fatalf("expected non-empty scopes_supported")
	}

	wASM := doReq(r, http.MethodGet, baseURL+"/.well-known/oauth-authorization-server", "", "", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "proxy.example.com",
	})
	if wASM.Code != http.StatusOK {
		t.Fatalf("GET auth-server metadata = %d: %s", wASM.Code, wASM.Body.String())
	}
	if !strings.Contains(wASM.Body.String(), `"issuer":"https://proxy.example.com"`) ||
		!strings.Contains(wASM.Body.String(), `"token_endpoint":"https://proxy.example.com/api/mcp/oauth/token"`) {
		t.Fatalf("unexpected ASM with forwarded headers: %s", wASM.Body.String())
	}

	// 3. DCR rejects invalid redirect_uris.
	badURIs := [][]string{
		{},
		{"http://evil.example/callback"},
		{"https://ok.example/callback#frag"},
		{"https://user:pass@ok.example/callback"},
		{"javascript:alert(1)"},
		{
			"https://a.example/1", "https://a.example/2", "https://a.example/3", "https://a.example/4",
			"https://a.example/5", "https://a.example/6", "https://a.example/7", "https://a.example/8",
			"https://a.example/9", "https://a.example/10", "https://a.example/11",
		},
	}
	for _, uris := range badURIs {
		wBad := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/register", map[string]any{
			"client_name":   "Bad Client",
			"redirect_uris": uris,
		}, nil)
		if wBad.Code != http.StatusBadRequest {
			t.Fatalf("DCR with invalid redirect_uris %v returned %d, want 400", uris, wBad.Code)
		}
	}

	// 4. DCR accepts valid https & loopback http redirect_uris.
	redirectURI := "http://127.0.0.1:43210/callback"
	wReg := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/register", map[string]any{
		"client_name":   "Desktop Claude",
		"redirect_uris": []string{redirectURI, "https://claude.ai/api/mcp/auth_callback"},
	}, nil)
	if wReg.Code != http.StatusCreated {
		t.Fatalf("DCR register = %d: %s", wReg.Code, wReg.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(wReg.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode DCR: %v", err)
	}
	if !strings.HasPrefix(regResp.ClientID, accounts.MCPOAuthClientIDPrefix) {
		t.Fatalf("client_id %q missing prefix %q", regResp.ClientID, accounts.MCPOAuthClientIDPrefix)
	}

	// 5. Authorize endpoint rejects invalid params (400, no redirect) and redirects valid request.
	verifier, challenge := makePKCEPair("abcdefghijklmnopqrstuvwxyz0123456789-._~ABCD")
	wBadAuth := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize?response_type=code&client_id="+regResp.ClientID+"&redirect_uri="+url.QueryEscape("https://attacker.example/cb")+"&code_challenge="+challenge+"&code_challenge_method=S256", "", "", nil)
	if wBadAuth.Code != http.StatusBadRequest {
		t.Fatalf("authorize with unregistered redirect_uri = %d, want 400", wBadAuth.Code)
	}

	authQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"xyz-state"},
		"scope":                 {"nodes:read invalid:scope system:read"},
		"resource":              {resourceURL + "/"},
	}.Encode()
	wAuth := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize?"+authQuery, "", "", nil)
	if wAuth.Code != http.StatusFound || wAuth.Header().Get("Location") != "/mcp/authorize?"+authQuery {
		t.Fatalf("authorize = %d Location=%q", wAuth.Code, wAuth.Header().Get("Location"))
	}

	// 6. Authorize info requires user login.
	wInfoUnauth := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize/info?"+authQuery, "", "", nil)
	if wInfoUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("authorize/info anonymous = %d, want 401", wInfoUnauth.Code)
	}
	wInfo := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize/info?"+authQuery, "", "", nil, sessionCookie)
	if wInfo.Code != http.StatusOK {
		t.Fatalf("authorize/info user = %d: %s", wInfo.Code, wInfo.Body.String())
	}
	if !strings.Contains(wInfo.Body.String(), `"nodes:read"`) || strings.Contains(wInfo.Body.String(), `"invalid:scope"`) {
		t.Fatalf("authorize/info unexpected scopes: %s", wInfo.Body.String())
	}
	if !strings.Contains(wInfo.Body.String(), `"default_scopes"`) {
		t.Fatalf("authorize/info missing default_scopes: %s", wInfo.Body.String())
	}

	// 7. Decision deny path.
	wDeny := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/decision", map[string]any{
		"approved":              false,
		"client_id":             regResp.ClientID,
		"redirect_uri":          redirectURI,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"state":                 "deny-state",
		"resource":              resourceURL,
	}, nil, sessionCookie)
	if wDeny.Code != http.StatusOK {
		t.Fatalf("decision deny = %d: %s", wDeny.Code, wDeny.Body.String())
	}
	if wDeny.Header().Get("X-Frame-Options") != "DENY" || wDeny.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Fatalf("decision missing framing headers: XFO=%q CSP=%q", wDeny.Header().Get("X-Frame-Options"), wDeny.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(wDeny.Body.String(), "error=access_denied") {
		t.Fatalf("decision deny unexpected body: %s", wDeny.Body.String())
	}

	// 8. Decision approve -> code, test bad PKCE consumes code so reuse fails.
	approveAndGetCode := func(scopes []string) string {
		t.Helper()
		w := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/decision", map[string]any{
			"approved":              true,
			"client_id":             regResp.ClientID,
			"redirect_uri":          redirectURI,
			"code_challenge":        challenge,
			"code_challenge_method": "S256",
			"state":                 "ok-state",
			"resource":              resourceURL,
			"scopes":                scopes,
		}, nil, sessionCookie)
		if w.Code != http.StatusOK {
			t.Fatalf("decision approve = %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data struct {
				RedirectTo string `json:"redirect_to"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode decision: %v", err)
		}
		u, err := url.Parse(resp.Data.RedirectTo)
		if err != nil {
			t.Fatalf("parse redirect_to: %v", err)
		}
		code := u.Query().Get("code")
		if code == "" || u.Query().Get("state") != "ok-state" {
			t.Fatalf("unexpected redirect_to: %s", resp.Data.RedirectTo)
		}
		return code
	}

	badPKCECode := approveAndGetCode([]string{rpc.ScopeNodesRead})
	wrongVerifierForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {badPKCECode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {"WRONG-verifier-0123456789012345678901234567890"},
		"resource":      {resourceURL},
	}.Encode()
	wWrongPKCE := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", wrongVerifierForm, "application/x-www-form-urlencoded", nil)
	if wWrongPKCE.Code != http.StatusBadRequest || !strings.Contains(wWrongPKCE.Body.String(), `"invalid_grant"`) {
		t.Fatalf("wrong PKCE = %d: %s", wWrongPKCE.Code, wWrongPKCE.Body.String())
	}

	// Code from failed PKCE exchange must not be reusable.
	reuseAfterFailForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {badPKCECode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resourceURL},
	}.Encode()
	wReuseFail := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", reuseAfterFailForm, "application/x-www-form-urlencoded", nil)
	if wReuseFail.Code != http.StatusBadRequest {
		t.Fatalf("reusing consumed code after PKCE failure = %d, want 400", wReuseFail.Code)
	}

	// 9. Valid PKCE exchange returns standard OAuth 2.1 JSON (not wrapped in {status, data}).
	goodCode := approveAndGetCode([]string{rpc.ScopeNodesRead})
	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {goodCode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resourceURL},
	}.Encode()
	wTok := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", tokenForm, "application/x-www-form-urlencoded", nil)
	if wTok.Code != http.StatusOK {
		t.Fatalf("token exchange = %d: %s", wTok.Code, wTok.Body.String())
	}
	if wTok.Header().Get("Cache-Control") != "no-store" || wTok.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("token response missing no-store headers")
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(wTok.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if !strings.HasPrefix(tokResp.AccessToken, accounts.MCPOAuthAccessTokenPrefix) ||
		!strings.HasPrefix(tokResp.RefreshToken, accounts.MCPOAuthRefreshTokenPrefix) ||
		tokResp.TokenType != "Bearer" || tokResp.ExpiresIn != 3600 || tokResp.Scope != "nodes:read" {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// Code cannot be reused after success.
	wReuse := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", tokenForm, "application/x-www-form-urlencoded", nil)
	if wReuse.Code != http.StatusBadRequest {
		t.Fatalf("reusing auth code = %d, want 400", wReuse.Code)
	}

	// 10. Resource isolation: kmo_at_ token cannot call /api/admin/client/list.
	wAdmin := doReq(r, http.MethodGet, baseURL+"/api/admin/client/list", "", "", map[string]string{
		"Authorization": "Bearer " + tokResp.AccessToken,
	})
	if wAdmin.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/admin/client/list with OAuth token = %d, want 401", wAdmin.Code)
	}

	// 11. /api/mcp accepts kmo_at_, enforces scope filtering and default data_masking=true.
	wListNodes := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_listClients", "arguments": map[string]any{}},
	}, map[string]string{"Authorization": "Bearer " + tokResp.AccessToken})
	if wListNodes.Code != http.StatusOK {
		t.Fatalf("MCP admin_listClients = %d: %s", wListNodes.Code, wListNodes.Body.String())
	}
	bodyNodes := wListNodes.Body.String()
	if strings.Contains(bodyNodes, "198.51.100.42") || strings.Contains(bodyNodes, "agent-secret-oauth-999") || strings.Contains(bodyNodes, "supersecret") {
		t.Fatalf("data masking failed for OAuth token: %s", bodyNodes)
	}
	if !strings.Contains(bodyNodes, "198.*.*.*") {
		t.Fatalf("expected masked IPv4 in OAuth MCP response: %s", bodyNodes)
	}

	wExec := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_exec", "arguments": map[string]any{"command": "id", "clients": []string{"node-oauth-1"}}},
	}, map[string]string{"Authorization": "Bearer " + tokResp.AccessToken})
	if !strings.Contains(wExec.Body.String(), "exec:run") {
		t.Fatalf("expected scope denial for admin_exec, got: %s", wExec.Body.String())
	}

	// 12. Refresh token rotates normally; old access token stops working.
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {regResp.ClientID},
		"resource":      {resourceURL},
	}.Encode()
	wRefresh := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refreshForm, "application/x-www-form-urlencoded", nil)
	if wRefresh.Code != http.StatusOK {
		t.Fatalf("refresh token = %d: %s", wRefresh.Code, wRefresh.Body.String())
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(wRefresh.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if refreshed.AccessToken == tokResp.AccessToken || refreshed.RefreshToken == tokResp.RefreshToken {
		t.Fatalf("expected rotated tokens")
	}

	wOldAccess := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + tokResp.AccessToken})
	if wOldAccess.Code != http.StatusUnauthorized {
		t.Fatalf("old access token after refresh = %d, want 401", wOldAccess.Code)
	}

	wNewAccess := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + refreshed.AccessToken})
	if wNewAccess.Code != http.StatusOK {
		t.Fatalf("new access token after refresh = %d: %s", wNewAccess.Code, wNewAccess.Body.String())
	}

	// 13. Replaying old refresh token revokes the entire grant!
	wReplay := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refreshForm, "application/x-www-form-urlencoded", nil)
	if wReplay.Code != http.StatusBadRequest {
		t.Fatalf("replayed refresh token = %d, want 400", wReplay.Code)
	}
	wAfterReplay := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + refreshed.AccessToken})
	if wAfterReplay.Code != http.StatusUnauthorized {
		t.Fatalf("new access token after replay revocation = %d, want 401", wAfterReplay.Code)
	}
	wNewRefreshAfterReplay := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {regResp.ClientID},
	}.Encode(), "application/x-www-form-urlencoded", nil)
	if wNewRefreshAfterReplay.Code != http.StatusBadRequest {
		t.Fatalf("new refresh token after replay revocation = %d, want 400", wNewRefreshAfterReplay.Code)
	}
}

func TestMCPOAuthRevokeAndAdminAPIKeysMerge(t *testing.T) {
	r := setupOAuthTestRouter(t)
	user, err := accounts.CreateAccount("oauth-merge-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	sessionToken, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "192.0.2.50", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionCookie := &http.Cookie{Name: "session_token", Value: sessionToken}

	// Create a static API key (older) and two OAuth grants (newer).
	staticKey, _, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Static Key",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create static key: %v", err)
	}
	dbcore.GetDBInstance().Model(&models.APIKey{}).Where("id = ?", staticKey.ID).Update("created_at", time.Now().UTC().Add(-2*time.Hour))

	client, err := accounts.CreateMCPOAuthClient("Cursor", []string{"https://cursor.example/cb"})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	grant1, access1, _, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   client.ClientID,
		ClientName: "Cursor Grant",
		UserUUID:   user.UUID,
		Resource:   "http://panel.test:8080/api/mcp",
		Scopes:     []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create grant1: %v", err)
	}
	grant2, access2, refresh2, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   client.ClientID,
		ClientName: "Revoke Me",
		UserUUID:   user.UUID,
		Resource:   "http://panel.test:8080/api/mcp",
		Scopes:     []string{rpc.ScopeSystemRead},
	})
	if err != nil {
		t.Fatalf("create grant2: %v", err)
	}

	// RFC 7009 revoke removes grant2 from list and invalidates its tokens.
	wRev := doReq(r, http.MethodPost, "http://panel.test:8080/api/mcp/oauth/revoke", url.Values{"token": {refresh2}}.Encode(), "application/x-www-form-urlencoded", nil)
	if wRev.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", wRev.Code, wRev.Body.String())
	}
	wRevokedMCP := doJSONReq(r, http.MethodPost, "http://panel.test:8080/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + access2})
	if wRevokedMCP.Code != http.StatusUnauthorized {
		t.Fatalf("revoked access token = %d, want 401", wRevokedMCP.Code)
	}

	// GET /api/admin/api-keys merges staticKey + active grant1 (not revoked grant2).
	wList := doReq(r, http.MethodGet, "http://panel.test:8080/api/admin/api-keys", "", "", nil, sessionCookie)
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/api-keys = %d: %s", wList.Code, wList.Body.String())
	}
	var listResp struct {
		Data struct {
			Keys []struct {
				ID            string   `json:"id"`
				Source        string   `json:"source"`
				OAuthClientID string   `json:"oauth_client_id"`
				Enabled       bool     `json:"enabled"`
				Scopes        []string `json:"scopes"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Data.Keys) != 2 {
		t.Fatalf("got %d keys, want 2: %s", len(listResp.Data.Keys), wList.Body.String())
	}
	if listResp.Data.Keys[0].ID != grant1.ID || listResp.Data.Keys[0].Source != "mcp_oauth" || listResp.Data.Keys[0].OAuthClientID != client.ClientID {
		t.Fatalf("unexpected first merged entry: %+v", listResp.Data.Keys[0])
	}
	if listResp.Data.Keys[1].ID != staticKey.ID || listResp.Data.Keys[1].Source != "api_key" {
		t.Fatalf("unexpected second merged entry: %+v", listResp.Data.Keys[1])
	}
	_ = grant2

	// Rotate rejects OAuth grant with 400.
	wRotate := doJSONReq(r, http.MethodPost, "http://panel.test:8080/api/admin/api-keys/"+grant1.ID+"/rotate", map[string]any{}, nil, sessionCookie)
	if wRotate.Code != http.StatusBadRequest {
		t.Fatalf("rotate OAuth grant = %d, want 400: %s", wRotate.Code, wRotate.Body.String())
	}

	// Patch disables grant1 and updates scopes.
	disabled := false
	wPatch := doJSONReq(r, http.MethodPatch, "http://panel.test:8080/api/admin/api-keys/"+grant1.ID, map[string]any{
		"enabled": disabled,
		"scopes":  []string{rpc.ScopeNodesRead, rpc.ScopeTasksRead},
	}, nil, sessionCookie)
	if wPatch.Code != http.StatusOK {
		t.Fatalf("patch OAuth grant = %d: %s", wPatch.Code, wPatch.Body.String())
	}
	wDisabledMCP := doJSONReq(r, http.MethodPost, "http://panel.test:8080/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + access1})
	if wDisabledMCP.Code != http.StatusUnauthorized {
		t.Fatalf("disabled OAuth grant = %d, want 401", wDisabledMCP.Code)
	}

	// Delete removes grant1.
	wDel := doReq(r, http.MethodDelete, "http://panel.test:8080/api/admin/api-keys/"+grant1.ID, "", "", nil, sessionCookie)
	if wDel.Code != http.StatusOK {
		t.Fatalf("delete OAuth grant = %d: %s", wDel.Code, wDel.Body.String())
	}
	if _, err := accounts.GetMCPOAuthGrantByID(grant1.ID); err == nil {
		t.Fatalf("expected grant1 to be deleted")
	}

	// Verify stale unused DCR client cleanup (>30 days without active grants).
	staleClient, err := accounts.CreateMCPOAuthClient("Stale", []string{"https://stale.example/cb"})
	if err != nil {
		t.Fatalf("create stale client: %v", err)
	}
	old := time.Now().UTC().Add(-31 * 24 * time.Hour)
	if err := dbcore.GetDBInstance().Model(&models.MCPOAuthClient{}).
		Where("client_id = ?", staleClient.ClientID).
		Update("created_at", old).Error; err != nil {
		t.Fatalf("age stale client: %v", err)
	}
	activeClient, err := accounts.CreateMCPOAuthClient("ActiveOld", []string{"https://active.example/cb"})
	if err != nil {
		t.Fatalf("create active client: %v", err)
	}
	if _, _, _, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   activeClient.ClientID,
		ClientName: activeClient.ClientName,
		UserUUID:   user.UUID,
		Resource:   "http://panel.test:8080/api/mcp",
		Scopes:     []string{rpc.ScopeNodesRead},
	}); err != nil {
		t.Fatalf("create grant for active client: %v", err)
	}
	if err := dbcore.GetDBInstance().Model(&models.MCPOAuthClient{}).
		Where("client_id = ?", activeClient.ClientID).
		Updates(map[string]any{"created_at": old, "last_used_at": old}).Error; err != nil {
		t.Fatalf("age active client: %v", err)
	}
	if _, err := accounts.CreateMCPOAuthClient("Fresh", []string{"https://fresh.example/cb"}); err != nil {
		t.Fatalf("create fresh client: %v", err)
	}
	if _, err := accounts.GetMCPOAuthClient(staleClient.ClientID); err == nil {
		t.Fatalf("expected stale unused DCR client to be cleaned up")
	}
	if _, err := accounts.GetMCPOAuthClient(activeClient.ClientID); err != nil {
		t.Fatalf("expected DCR client with active grant to be kept: %v", err)
	}
}

func TestMCPGetUnauthenticatedReturns401WithWWWAuthenticate(t *testing.T) {
	r := setupOAuthTestRouter(t)
	user, err := accounts.CreateAccount("mcp-get-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	client, err := accounts.CreateMCPOAuthClient("Inspector", []string{"https://inspector.example/cb"})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	baseURL := "https://panel.example.com"
	_, accessToken, _, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   client.ClientID,
		ClientName: client.ClientName,
		UserUUID:   user.UUID,
		Resource:   baseURL + "/api/mcp",
		Scopes:     []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create grant: %v", err)
	}

	wUnauth := doReq(r, http.MethodGet, "http://internal:8080/api/mcp", "", "", map[string]string{
		"X-Forwarded-Host": "panel.example.com",
		"CF-Visitor":       `{"scheme":"https"}`,
	})
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/mcp = %d, want 401", wUnauth.Code)
	}
	wantMeta := `resource_metadata="` + baseURL + `/.well-known/oauth-protected-resource/api/mcp"`
	if got := wUnauth.Header().Get("WWW-Authenticate"); !strings.Contains(got, wantMeta) {
		t.Fatalf("WWW-Authenticate = %q, missing %s", got, wantMeta)
	}

	wAuth := doReq(r, http.MethodGet, "http://internal:8080/api/mcp", "", "", map[string]string{
		"Authorization":    "Bearer " + accessToken,
		"X-Forwarded-Host": "panel.example.com",
		"CF-Visitor":       `{"scheme":"https"}`,
	})
	if wAuth.Code != http.StatusMethodNotAllowed {
		t.Fatalf("authenticated GET /api/mcp = %d, want 405", wAuth.Code)
	}
}

func TestMCPOAuthDiscoveryAliasesAndForwardedHeaders(t *testing.T) {
	r := setupOAuthTestRouter(t)
	_ = config.Set(config.PrivateSiteKey, true)
	t.Cleanup(func() { _ = config.Set(config.PrivateSiteKey, false) })

	paths := []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/api/mcp",
		"/.well-known/openid-configuration",
		"/.well-known/openid-configuration/api/mcp",
	}

	headerCases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "X-Forwarded-Scheme",
			headers: map[string]string{"X-Forwarded-Host": "s1.example.com", "X-Forwarded-Scheme": "https"},
			want:    "https://s1.example.com",
		},
		{
			name:    "CF-Visitor",
			headers: map[string]string{"X-Forwarded-Host": "s2.example.com", "CF-Visitor": `{"scheme":"https"}`},
			want:    "https://s2.example.com",
		},
		{
			name:    "Forwarded",
			headers: map[string]string{"X-Forwarded-Host": "s3.example.com", "Forwarded": `for=192.0.2.1; proto="https"; host=s3.example.com`},
			want:    "https://s3.example.com",
		},
	}

	for _, path := range paths {
		for _, hc := range headerCases {
			w := doReq(r, http.MethodGet, "http://internal:8080"+path, "", "", hc.headers)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s (%s) = %d: %s", path, hc.name, w.Code, w.Body.String())
			}
			var meta map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &meta); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			if meta["issuer"] != hc.want {
				t.Fatalf("GET %s (%s) issuer = %v, want %s", path, hc.name, meta["issuer"], hc.want)
			}
			if cimd, ok := meta["client_id_metadata_document_supported"].(bool); !ok || !cimd {
				t.Fatalf("GET %s missing client_id_metadata_document_supported=true: %v", path, meta)
			}
			for _, field := range []string{"token_endpoint_auth_methods_supported", "revocation_endpoint_auth_methods_supported"} {
				raw, _ := json.Marshal(meta[field])
				s := string(raw)
				for _, want := range []string{`"none"`, `"client_secret_post"`, `"client_secret_basic"`} {
					if !strings.Contains(s, want) {
						t.Fatalf("GET %s %s = %s, missing %s", path, field, s, want)
					}
				}
			}
		}
	}
}

func TestMCPOAuthConfidentialClientsBasicAndPost(t *testing.T) {
	r := setupOAuthTestRouter(t)
	user, err := accounts.CreateAccount("oauth-conf-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	sessionToken, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "192.0.2.50", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionCookie := &http.Cookie{Name: "session_token", Value: sessionToken}

	baseURL := "http://panel.test:8080"
	resourceURL := baseURL + "/api/mcp"
	redirectURI := "https://gemini.google.com/oauth/callback"
	verifier, challenge := makePKCEPair("conf-client-verifier-0123456789-ABCDEFGHIJK")

	// Reject unsupported auth method.
	wBadMethod := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/register", map[string]any{
		"client_name":                "Bad Method",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "private_key_jwt",
	}, nil)
	if wBadMethod.Code != http.StatusBadRequest || !strings.Contains(wBadMethod.Body.String(), `"invalid_client_metadata"`) {
		t.Fatalf("unsupported auth method = %d: %s", wBadMethod.Code, wBadMethod.Body.String())
	}

	issueAuthCode := func(clientID string) string {
		t.Helper()
		w := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/decision", map[string]any{
			"approved":              true,
			"client_id":             clientID,
			"redirect_uri":          redirectURI,
			"code_challenge":        challenge,
			"code_challenge_method": "S256",
			"state":                 "conf-state",
			"resource":              resourceURL,
			"scopes":                []string{rpc.ScopeNodesRead},
		}, nil, sessionCookie)
		if w.Code != http.StatusOK {
			t.Fatalf("decision approve = %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data struct {
				RedirectTo string `json:"redirect_to"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode decision: %v", err)
		}
		u, _ := url.Parse(resp.Data.RedirectTo)
		return u.Query().Get("code")
	}

	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			wReg := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/register", map[string]any{
				"client_name":                "Gemini " + method,
				"redirect_uris":              []string{redirectURI},
				"token_endpoint_auth_method": method,
			}, nil)
			if wReg.Code != http.StatusCreated {
				t.Fatalf("register %s = %d: %s", method, wReg.Code, wReg.Body.String())
			}
			var reg struct {
				ClientID                string `json:"client_id"`
				ClientSecret            string `json:"client_secret"`
				ClientSecretExpiresAt   *int   `json:"client_secret_expires_at"`
				TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
			}
			if err := json.Unmarshal(wReg.Body.Bytes(), &reg); err != nil {
				t.Fatalf("decode register: %v", err)
			}
			if !strings.HasPrefix(reg.ClientSecret, accounts.MCPOAuthClientSecretPrefix) ||
				reg.TokenEndpointAuthMethod != method ||
				reg.ClientSecretExpiresAt == nil || *reg.ClientSecretExpiresAt != 0 {
				t.Fatalf("unexpected confidential DCR response: %+v", reg)
			}

			code := issueAuthCode(reg.ClientID)
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {redirectURI},
				"code_verifier": {verifier},
				"resource":      {resourceURL},
			}

			// Wrong secret -> 401 invalid_client (must NOT consume the valid auth code).
			var wWrong *httptest.ResponseRecorder
			if method == "client_secret_basic" {
				creds := base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(reg.ClientID) + ":" + url.QueryEscape("wrong-secret")))
				wWrong = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", form.Encode(), "application/x-www-form-urlencoded", map[string]string{
					"Authorization": "Basic " + creds,
				})
			} else {
				badForm := url.Values{}
				for k, v := range form {
					badForm[k] = v
				}
				badForm.Set("client_id", reg.ClientID)
				badForm.Set("client_secret", "wrong-secret")
				wWrong = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", badForm.Encode(), "application/x-www-form-urlencoded", nil)
			}
			if wWrong.Code != http.StatusUnauthorized || !strings.Contains(wWrong.Body.String(), `"invalid_client"`) {
				t.Fatalf("wrong secret = %d: %s", wWrong.Code, wWrong.Body.String())
			}

			// Valid secret succeeds.
			var wTok *httptest.ResponseRecorder
			if method == "client_secret_basic" {
				creds := base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(reg.ClientID) + ":" + url.QueryEscape(reg.ClientSecret)))
				wTok = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", form.Encode(), "application/x-www-form-urlencoded", map[string]string{
					"Authorization": "Basic " + creds,
				})
			} else {
				goodForm := url.Values{}
				for k, v := range form {
					goodForm[k] = v
				}
				goodForm.Set("client_id", reg.ClientID)
				goodForm.Set("client_secret", reg.ClientSecret)
				wTok = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", goodForm.Encode(), "application/x-www-form-urlencoded", nil)
			}
			if wTok.Code != http.StatusOK {
				t.Fatalf("valid secret token exchange = %d: %s", wTok.Code, wTok.Body.String())
			}
			var tok struct {
				RefreshToken string `json:"refresh_token"`
			}
			if err := json.Unmarshal(wTok.Body.Bytes(), &tok); err != nil {
				t.Fatalf("decode token: %v", err)
			}

			// Refresh without client credentials -> 401 invalid_client.
			refreshNoCred := url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {tok.RefreshToken},
				"resource":      {resourceURL},
			}
			wRefNoCred := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refreshNoCred.Encode(), "application/x-www-form-urlencoded", nil)
			if wRefNoCred.Code != http.StatusUnauthorized || !strings.Contains(wRefNoCred.Body.String(), `"invalid_client"`) {
				t.Fatalf("refresh without credentials = %d: %s", wRefNoCred.Code, wRefNoCred.Body.String())
			}

			// Refresh with valid credentials succeeds.
			var wRef *httptest.ResponseRecorder
			if method == "client_secret_basic" {
				creds := base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(reg.ClientID) + ":" + url.QueryEscape(reg.ClientSecret)))
				wRef = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refreshNoCred.Encode(), "application/x-www-form-urlencoded", map[string]string{
					"Authorization": "Basic " + creds,
				})
			} else {
				refreshForm := url.Values{
					"grant_type":    {"refresh_token"},
					"refresh_token": {tok.RefreshToken},
					"client_id":     {reg.ClientID},
					"client_secret": {reg.ClientSecret},
					"resource":      {resourceURL},
				}
				wRef = doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refreshForm.Encode(), "application/x-www-form-urlencoded", nil)
			}
			if wRef.Code != http.StatusOK {
				t.Fatalf("refresh with valid secret = %d: %s", wRef.Code, wRef.Body.String())
			}
		})
	}
}

func TestMCPOAuthCIMDFlowAndSSRFProtection(t *testing.T) {
	r := setupOAuthTestRouter(t)
	user, err := accounts.CreateAccount("oauth-cimd-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	sessionToken, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "192.0.2.50", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionCookie := &http.Cookie{Name: "session_token", Value: sessionToken}

	origFetch := cimdFetchFunc
	origLookup := cimdLookupIPAddr
	t.Cleanup(func() {
		cimdFetchFunc = origFetch
		cimdLookupIPAddr = origLookup
		resetCIMDCache()
	})

	const (
		cimdClientID = "https://client.example.com/oauth/metadata.json"
		redirectURI  = "https://client.example.com/oauth/callback"
		baseURL      = "http://panel.test:8080"
		resourceURL  = "http://panel.test:8080/api/mcp"
	)
	fetchCount := 0
	cimdFetchFunc = func(ctx context.Context, clientID string) ([]byte, error) {
		fetchCount++
		switch clientID {
		case cimdClientID:
			return json.Marshal(map[string]any{
				"client_id":                  cimdClientID,
				"client_name":                "CIMD Gemini Client",
				"redirect_uris":              []string{redirectURI},
				"token_endpoint_auth_method": "none",
			})
		case "https://mismatch.example.com/oauth/metadata.json":
			return json.Marshal(map[string]any{
				"client_id":     "https://other.example.com/oauth/metadata.json",
				"client_name":   "Evil",
				"redirect_uris": []string{redirectURI},
			})
		case "https://secret-cimd.example.com/oauth/metadata.json":
			return json.Marshal(map[string]any{
				"client_id":                  "https://secret-cimd.example.com/oauth/metadata.json",
				"redirect_uris":              []string{redirectURI},
				"token_endpoint_auth_method": "client_secret_post",
			})
		default:
			t.Fatalf("unexpected CIMD fetch for %s", clientID)
			return nil, nil
		}
	}

	verifier, challenge := makePKCEPair("cimd-verifier-abcdefghijklmnopqrstuvwxyz012345")

	// 1. SSRF / invalid URLs are rejected before any fetch.
	for _, badID := range []string{
		"https://127.0.0.1/metadata.json",
		"https://10.0.0.5/metadata.json",
		"https://[::1]/metadata.json",
		"https://localhost/metadata.json",
		"https://app.internal/metadata.json",
		"https://client.example.com/",
		"https://client.example.com/a/../metadata.json",
		"https://user:pass@client.example.com/metadata.json",
		"https://client.example.com/metadata.json#frag",
	} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {badID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}.Encode()
		w := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize?"+q, "", "", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("authorize bad CIMD URL %q = %d, want 400", badID, w.Code)
		}
	}
	if fetchCount != 0 {
		t.Fatalf("bad CIMD URLs must not invoke fetcher, got %d fetches", fetchCount)
	}

	// 2. DialContext rejects domains resolving to private/loopback/link-local IPs.
	for _, badIP := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.10", "169.254.169.254", "::1", "0.0.0.0"} {
		cimdLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP(badIP)}}, nil
		}
		dialFn := safeCIMDDialContext(&net.Dialer{Timeout: time.Second})
		if _, err := dialFn(context.Background(), "tcp", "ssrf.example.com:443"); err == nil {
			t.Fatalf("safeCIMDDialContext allowed private/reserved IP %s", badIP)
		}
	}

	// 3. Mismatched client_id and non-"none" auth method are rejected.
	for _, badDocID := range []string{
		"https://mismatch.example.com/oauth/metadata.json",
		"https://secret-cimd.example.com/oauth/metadata.json",
	} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {badDocID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}.Encode()
		w := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize?"+q, "", "", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("authorize invalid CIMD doc %q = %d, want 400", badDocID, w.Code)
		}
	}

	// 4. Valid CIMD full flow: authorize -> authorize/info -> decision -> token -> refresh.
	authQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {cimdClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"cimd-state"},
		"scope":                 {"nodes:read"},
		"resource":              {resourceURL},
	}.Encode()

	fetchesBefore := fetchCount
	wAuth := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize?"+authQuery, "", "", nil)
	if wAuth.Code != http.StatusFound {
		t.Fatalf("CIMD authorize = %d: %s", wAuth.Code, wAuth.Body.String())
	}
	wInfo := doReq(r, http.MethodGet, baseURL+"/api/mcp/oauth/authorize/info?"+authQuery, "", "", nil, sessionCookie)
	if wInfo.Code != http.StatusOK || !strings.Contains(wInfo.Body.String(), `"CIMD Gemini Client"`) {
		t.Fatalf("CIMD authorize/info = %d: %s", wInfo.Code, wInfo.Body.String())
	}
	wDec := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/decision", map[string]any{
		"approved":              true,
		"client_id":             cimdClientID,
		"redirect_uri":          redirectURI,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"state":                 "cimd-state",
		"resource":              resourceURL,
		"scopes":                []string{rpc.ScopeNodesRead},
	}, nil, sessionCookie)
	if wDec.Code != http.StatusOK {
		t.Fatalf("CIMD decision = %d: %s", wDec.Code, wDec.Body.String())
	}
	if fetchCount-fetchesBefore != 1 {
		t.Fatalf("expected CIMD document to be fetched once and cached, got %d", fetchCount-fetchesBefore)
	}

	var decResp struct {
		Data struct {
			RedirectTo string `json:"redirect_to"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wDec.Body.Bytes(), &decResp); err != nil {
		t.Fatalf("decode CIMD decision: %v", err)
	}
	u, _ := url.Parse(decResp.Data.RedirectTo)
	code := u.Query().Get("code")
	if code == "" {
		t.Fatalf("CIMD decision missing code: %s", decResp.Data.RedirectTo)
	}

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {cimdClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resourceURL},
	}.Encode()
	wTok := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", tokForm, "application/x-www-form-urlencoded", nil)
	if wTok.Code != http.StatusOK {
		t.Fatalf("CIMD token exchange = %d: %s", wTok.Code, wTok.Body.String())
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(wTok.Body.Bytes(), &tok); err != nil {
		t.Fatalf("decode CIMD token: %v", err)
	}

	wPing := doJSONReq(r, http.MethodPost, baseURL+"/api/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "ping",
	}, map[string]string{"Authorization": "Bearer " + tok.AccessToken})
	if wPing.Code != http.StatusOK {
		t.Fatalf("CIMD MCP ping = %d: %s", wPing.Code, wPing.Body.String())
	}

	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok.RefreshToken},
		"client_id":     {cimdClientID},
		"resource":      {resourceURL},
	}.Encode()
	wRef := doReq(r, http.MethodPost, baseURL+"/api/mcp/oauth/token", refForm, "application/x-www-form-urlencoded", nil)
	if wRef.Code != http.StatusOK {
		t.Fatalf("CIMD token refresh = %d: %s", wRef.Code, wRef.Body.String())
	}
}

func TestMCPOAuthHighFrequencyWithCORSAndRateLimitResponse(t *testing.T) {
	setupOAuthTestRouter(t) // reset DB, rate limits, and enable MCP
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(security.NewCorsController(true, "").Middleware())
	r.Use(api.IdentityMiddleware())
	r.Use(api.PrivateSiteMiddleware())
	r.GET("/api/mcp", HandleHTTP)
	r.POST("/api/mcp", HandleHTTP)

	user, err := accounts.CreateAccount("oauth-burst-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	_, apiKeySecret, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Burst Regular Key",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	const (
		baseURL     = "https://panel.test"
		resourceURL = baseURL + "/api/mcp"
	)
	_, accessToken, _, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
		ClientID:   "kmc_burstclient",
		ClientName: "Burst Client",
		UserUUID:   user.UUID,
		Resource:   resourceURL,
		Scopes:     []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create oauth grant: %v", err)
	}

	// 40 consecutive valid requests with Origin header previously triggered a 401
	// lockout at request #16 because both CORS and IdentityMiddleware recorded failures.
	for i := 0; i < 40; i++ {
		w := doJSONReq(r, http.MethodPost, resourceURL, map[string]any{
			"jsonrpc": "2.0", "id": i + 1, "method": "ping",
		}, map[string]string{
			"Authorization": "Bearer " + accessToken,
			"Origin":        "https://gemini.google.com",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("request %d = %d: %s", i+1, w.Code, w.Body.String())
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://gemini.google.com" {
			t.Fatalf("request %d Access-Control-Allow-Origin = %q, want https://gemini.google.com", i+1, got)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("request %d Access-Control-Allow-Credentials = %q, want empty", i+1, got)
		}
	}

	// Lowercase "bearer " scheme works on /api/mcp.
	wLower := doJSONReq(r, http.MethodPost, resourceURL, map[string]any{
		"jsonrpc": "2.0", "id": 41, "method": "ping",
	}, map[string]string{
		"Authorization": "bearer " + accessToken,
	})
	if wLower.Code != http.StatusOK {
		t.Fatalf("lowercase bearer ping = %d: %s", wLower.Code, wLower.Body.String())
	}

	// 30 invalid kmo_at_ tokens from a distinct IP return 401; subsequent call returns 429 with Retry-After
	// instead of silent 401, while regular API keys from that IP stay usable.
	const badIP = "203.0.113.88:12345"
	doWithIP := func(auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, resourceURL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", auth)
		req.Header.Set("Origin", "https://gemini.google.com")
		req.RemoteAddr = badIP
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	for i := 0; i < 30; i++ {
		if w := doWithIP("Bearer kmo_at_invalid000000000000000000000"); w.Code != http.StatusUnauthorized {
			t.Fatalf("invalid attempt %d = %d, want 401", i+1, w.Code)
		}
	}
	wLimited := doWithIP("Bearer " + accessToken)
	if wLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited request = %d, want 429: %s", wLimited.Code, wLimited.Body.String())
	}
	if wLimited.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}
	if wAPIKey := doWithIP("Bearer " + apiKeySecret); wAPIKey.Code != http.StatusOK {
		t.Fatalf("regular API key on OAuth-limited IP = %d, want 200: %s", wAPIKey.Code, wAPIKey.Body.String())
	}
}
