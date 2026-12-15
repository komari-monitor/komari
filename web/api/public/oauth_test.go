package public

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"
	"github.com/komari-monitor/komari/web/api/admin"
	"github.com/komari-monitor/komari/web/oauth"
	"github.com/komari-monitor/komari/web/oauth/factory"
	"github.com/pquerna/otp/totp"
)

type mockOAuthConfig struct {
	Dummy string `json:"dummy"`
}

type mockOAuthProvider struct {
	mu          sync.Mutex
	cfg         mockOAuthConfig
	validStates map[string]bool
	nextUserID  string
}

var (
	mockProviderOnce sync.Once
	activeMock       *mockOAuthProvider
)

func (m *mockOAuthProvider) GetName() string { return "mocktest" }
func (m *mockOAuthProvider) GetConfiguration() factory.Configuration {
	return &m.cfg
}
func (m *mockOAuthProvider) GetAuthorizationURL(redirectURI string) (string, string) {
	state := utils.GenerateRandomString(16)
	m.mu.Lock()
	m.validStates[state] = true
	m.mu.Unlock()
	return fmt.Sprintf("https://idp.example/authorize?state=%s&redirect_uri=%s", url.QueryEscape(state), url.QueryEscape(redirectURI)), state
}
func (m *mockOAuthProvider) OnCallback(_ *gin.Context, state string, query map[string]string, _ string) (factory.OidcCallback, error) {
	m.mu.Lock()
	ok := m.validStates[state]
	delete(m.validStates, state)
	uid := m.nextUserID
	m.mu.Unlock()
	if !ok {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	if query["code"] == "" {
		return factory.OidcCallback{}, fmt.Errorf("missing code")
	}
	return factory.OidcCallback{UserId: uid}, nil
}
func (m *mockOAuthProvider) Init() error {
	m.mu.Lock()
	m.validStates = map[string]bool{}
	m.nextUserID = "external-user-42"
	m.mu.Unlock()
	activeMock = m
	return nil
}
func (m *mockOAuthProvider) Destroy() error { return nil }

func registerMockProvider(t *testing.T) *mockOAuthProvider {
	t.Helper()
	mockProviderOnce.Do(func() {
		factory.RegisterOidcProvider(func() factory.IOidcProvider {
			return &mockOAuthProvider{}
		})
	})
	if err := oauth.LoadProvider("mocktest", `{}`); err != nil {
		t.Fatalf("LoadProvider mocktest: %v", err)
	}
	if activeMock == nil {
		t.Fatal("mock provider not initialized")
	}
	return activeMock
}

func setupOAuthTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	for _, model := range []any{
		&models.User{},
		&models.Session{},
		&models.TwoFactorRecoveryCode{},
		&models.APIKey{},
	} {
		if err := db.Where("1 = 1").Delete(model).Error; err != nil {
			t.Fatalf("clean %T: %v", model, err)
		}
	}
	accounts.ResetAllSecurityRateLimits()
	accounts.RevokeAllStepUps()
	oauth.ResetFlowCachesForTest()
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatalf("enable oauth: %v", err)
	}
	t.Cleanup(func() {
		_ = config.Set(config.OAuthEnabledKey, false)
		oauth.ResetFlowCachesForTest()
	})

	r := gin.New()
	r.Use(api.IdentityMiddleware())
	r.GET("/api/oauth", OAuth)
	r.GET("/api/oauth_callback", OAuthCallback)
	r.GET("/api/oauth/2fa/status", OAuth2FAStatus)
	r.POST("/api/oauth/2fa", VerifyOAuth2FA)
	r.DELETE("/api/oauth/2fa", CancelOAuth2FA)

	adminOAuth := r.Group("/api/admin/oauth2", api.RequireRole(api.RoleAdmin), api.RequireUserSession())
	{
		adminOAuth.POST("/bind", api.RequireSensitive2FA(), admin.BindingExternalAccount)
		adminOAuth.POST("/unbind", api.RequireSensitive2FA(), admin.UnbindExternalAccount)
	}
	return r
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestQQOAuthProviderIsRemoved(t *testing.T) {
	oauth.All()
	if _, exists := factory.GetConstructor("qq"); exists {
		t.Fatal("QQ OAuth provider must be removed")
	}
}

func TestOAuthBindingRequiresPost2FAAndStrictState(t *testing.T) {
	r := setupOAuthTestRouter(t)
	mock := registerMockProvider(t)

	user, err := accounts.CreateAccount("oauth-bind-admin", "Strong-password1")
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
	sessCookie, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "198.51.100.30", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 1. GET /api/admin/oauth2/bind is gone (404/405).
	wGetBind := httptest.NewRecorder()
	reqGetBind := httptest.NewRequest(http.MethodGet, "/api/admin/oauth2/bind", nil)
	reqGetBind.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	r.ServeHTTP(wGetBind, reqGetBind)
	if wGetBind.Code != http.StatusNotFound && wGetBind.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/admin/oauth2/bind status = %d, want 404/405", wGetBind.Code)
	}

	// 2. POST /api/admin/oauth2/bind without 2FA must fail with 401.
	wBindNo2FA := httptest.NewRecorder()
	reqBindNo2FA := httptest.NewRequest(http.MethodPost, "/api/admin/oauth2/bind", nil)
	reqBindNo2FA.RemoteAddr = "198.51.100.30:1111"
	reqBindNo2FA.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	r.ServeHTTP(wBindNo2FA, reqBindNo2FA)
	if wBindNo2FA.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/admin/oauth2/bind without 2FA status = %d, want 401", wBindNo2FA.Code)
	}

	// 3. POST /api/admin/oauth2/bind with valid 2FA returns auth_url and sets oauth_state cookie.
	wBindOK := httptest.NewRecorder()
	reqBindOK := httptest.NewRequest(http.MethodPost, "/api/admin/oauth2/bind", nil)
	reqBindOK.RemoteAddr = "198.51.100.30:1111"
	reqBindOK.Header.Set("X-2FA-Code", totpCode)
	reqBindOK.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	r.ServeHTTP(wBindOK, reqBindOK)
	if wBindOK.Code != http.StatusOK {
		t.Fatalf("POST /api/admin/oauth2/bind with 2FA status = %d: %s", wBindOK.Code, wBindOK.Body.String())
	}
	var bindResp struct {
		Data struct {
			AuthURL string `json:"auth_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wBindOK.Body.Bytes(), &bindResp); err != nil || !strings.Contains(bindResp.Data.AuthURL, "https://idp.example/authorize") {
		t.Fatalf("unexpected bind response: %s", wBindOK.Body.String())
	}
	stateCookie := findCookie(wBindOK.Result(), "oauth_state")
	if stateCookie == nil || stateCookie.Value == "" {
		t.Fatal("expected oauth_state cookie from POST /api/admin/oauth2/bind")
	}

	// 4. Mismatched state on callback must be rejected with 400.
	wBadState := httptest.NewRecorder()
	reqBadState := httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=abc&state=wrong-state", nil)
	reqBadState.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	reqBadState.AddCookie(&http.Cookie{Name: "oauth_state", Value: stateCookie.Value})
	r.ServeHTTP(wBadState, reqBadState)
	if wBadState.Code != http.StatusBadRequest {
		t.Fatalf("mismatched state status = %d, want 400", wBadState.Code)
	}

	// 5. Valid callback with matching state binds the account and redirects to /admin/account.
	mock.mu.Lock()
	mock.nextUserID = "gh-999"
	mock.mu.Unlock()
	wCallback := httptest.NewRecorder()
	reqCallback := httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=abc&state="+url.QueryEscape(stateCookie.Value), nil)
	reqCallback.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	reqCallback.AddCookie(&http.Cookie{Name: "oauth_state", Value: stateCookie.Value})
	r.ServeHTTP(wCallback, reqCallback)
	if wCallback.Code != http.StatusFound || wCallback.Header().Get("Location") != "/admin/account" {
		t.Fatalf("valid bind callback = %d loc=%q body=%s", wCallback.Code, wCallback.Header().Get("Location"), wCallback.Body.String())
	}
	reloaded, err := accounts.GetUserByUUID(user.UUID)
	if err != nil || reloaded.SSOID != "mocktest_gh-999" {
		t.Fatalf("expected user SSOID=mocktest_gh-999, got %q err=%v", reloaded.SSOID, err)
	}

	// 6. Attempting to bind again while already bound must be rejected with 409 (no silent overwrite).
	wRebind := httptest.NewRecorder()
	reqRebind := httptest.NewRequest(http.MethodPost, "/api/admin/oauth2/bind", nil)
	reqRebind.RemoteAddr = "198.51.100.30:1111"
	reqRebind.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	r.ServeHTTP(wRebind, reqRebind)
	if wRebind.Code != http.StatusConflict {
		t.Fatalf("rebind while already bound status = %d, want 409", wRebind.Code)
	}

	// 7. Legacy binding_external_account cookie on a login OAuth flow must NOT bind an account.
	if err := accounts.UnbindExternalAccount(user.UUID); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	wStartLogin := httptest.NewRecorder()
	r.ServeHTTP(wStartLogin, httptest.NewRequest(http.MethodGet, "/api/oauth", nil))
	loginStateCookie := findCookie(wStartLogin.Result(), "oauth_state")
	if loginStateCookie == nil {
		t.Fatal("expected oauth_state from GET /api/oauth")
	}
	wSpoofBind := httptest.NewRecorder()
	reqSpoofBind := httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=abc&state="+url.QueryEscape(loginStateCookie.Value), nil)
	reqSpoofBind.AddCookie(&http.Cookie{Name: "session_token", Value: sessCookie})
	reqSpoofBind.AddCookie(&http.Cookie{Name: "oauth_state", Value: loginStateCookie.Value})
	reqSpoofBind.AddCookie(&http.Cookie{Name: "binding_external_account", Value: user.UUID})
	r.ServeHTTP(wSpoofBind, reqSpoofBind)
	if wSpoofBind.Code != http.StatusUnauthorized {
		t.Fatalf("legacy binding_external_account cookie should be ignored (treated as unbound login -> 401), got %d", wSpoofBind.Code)
	}
	afterSpoof, _ := accounts.GetUserByUUID(user.UUID)
	if afterSpoof.SSOID != "" {
		t.Fatalf("legacy cookie unexpectedly bound SSOID=%q", afterSpoof.SSOID)
	}
}

func TestOAuthLoginEnforces2FA(t *testing.T) {
	r := setupOAuthTestRouter(t)
	mock := registerMockProvider(t)

	user, err := accounts.CreateAccount("oauth-2fa-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	if err := accounts.BindingExternalAccount(user.UUID, "mocktest_u-2fa"); err != nil {
		t.Fatalf("bind account: %v", err)
	}
	setup, err := accounts.Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}
	totpCode, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	recoveryCodes, err := accounts.Confirm2FASetup(user.UUID, setup.SetupToken, totpCode)
	if err != nil || len(recoveryCodes) == 0 {
		t.Fatalf("Confirm2FASetup: %v", err)
	}

	// Start OAuth login.
	wStart := httptest.NewRecorder()
	r.ServeHTTP(wStart, httptest.NewRequest(http.MethodGet, "/api/oauth", nil))
	if wStart.Code != http.StatusFound {
		t.Fatalf("GET /api/oauth status = %d", wStart.Code)
	}
	stateCookie := findCookie(wStart.Result(), "oauth_state")
	if stateCookie == nil {
		t.Fatal("missing oauth_state cookie")
	}

	// Callback for 2FA-enabled user must NOT issue session_token; must issue oauth_2fa_token & redirect to /admin/login?oauth_2fa=1.
	mock.mu.Lock()
	mock.nextUserID = "u-2fa"
	mock.mu.Unlock()
	wCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=ok&state="+url.QueryEscape(stateCookie.Value), nil)
	reqCB.AddCookie(&http.Cookie{Name: "oauth_state", Value: stateCookie.Value})
	r.ServeHTTP(wCB, reqCB)
	if wCB.Code != http.StatusFound || wCB.Header().Get("Location") != "/admin/login?oauth_2fa=1" {
		t.Fatalf("2FA OAuth callback = %d loc=%q body=%s", wCB.Code, wCB.Header().Get("Location"), wCB.Body.String())
	}
	if sess := findCookie(wCB.Result(), "session_token"); sess != nil && sess.Value != "" {
		t.Fatalf("2FA-enabled OAuth login must not issue session_token before 2FA verification")
	}
	pendingCookie := findCookie(wCB.Result(), oauth2FACookieName)
	if pendingCookie == nil || pendingCookie.Value == "" {
		t.Fatal("expected oauth_2fa_token cookie")
	}

	// GET /api/oauth/2fa/status reports pending challenge.
	wStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodGet, "/api/oauth/2fa/status", nil)
	reqStatus.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: pendingCookie.Value})
	r.ServeHTTP(wStatus, reqStatus)
	if wStatus.Code != http.StatusOK || !strings.Contains(wStatus.Body.String(), `"pending":true`) || !strings.Contains(wStatus.Body.String(), `"oauth-2fa-admin"`) {
		t.Fatalf("unexpected 2FA status response: %d %s", wStatus.Code, wStatus.Body.String())
	}

	// Wrong 2FA code returns 401 and does not issue session_token.
	wWrong := httptest.NewRecorder()
	reqWrong := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa", bytes.NewBufferString(`{"2fa_code":"000000"}`))
	reqWrong.Header.Set("Content-Type", "application/json")
	reqWrong.RemoteAddr = "198.51.100.40:5555"
	reqWrong.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: pendingCookie.Value})
	r.ServeHTTP(wWrong, reqWrong)
	if wWrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong OAuth 2FA code status = %d, want 401", wWrong.Code)
	}
	if sess := findCookie(wWrong.Result(), "session_token"); sess != nil && sess.Value != "" {
		t.Fatal("wrong 2FA code must not issue session_token")
	}

	// Valid recovery code completes OAuth login and issues session_token.
	wPass := httptest.NewRecorder()
	reqPass := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa", bytes.NewBufferString(`{"recovery_code":"`+recoveryCodes[0]+`"}`))
	reqPass.Header.Set("Content-Type", "application/json")
	reqPass.RemoteAddr = "198.51.100.40:5555"
	reqPass.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: pendingCookie.Value})
	r.ServeHTTP(wPass, reqPass)
	if wPass.Code != http.StatusOK {
		t.Fatalf("valid OAuth 2FA status = %d: %s", wPass.Code, wPass.Body.String())
	}
	sessCookie := findCookie(wPass.Result(), "session_token")
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("expected session_token cookie after completing OAuth 2FA")
	}
	if uid, err := accounts.GetSession(sessCookie.Value); err != nil || uid != user.UUID {
		t.Fatalf("issued session did not resolve to user: uid=%q err=%v", uid, err)
	}

	// Replaying the consumed pending cookie must fail with 401.
	wReplay := httptest.NewRecorder()
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa", bytes.NewBufferString(`{"recovery_code":"`+recoveryCodes[1]+`"}`))
	reqReplay.Header.Set("Content-Type", "application/json")
	reqReplay.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: pendingCookie.Value})
	r.ServeHTTP(wReplay, reqReplay)
	if wReplay.Code != http.StatusUnauthorized {
		t.Fatalf("replayed oauth_2fa_token status = %d, want 401", wReplay.Code)
	}
}
