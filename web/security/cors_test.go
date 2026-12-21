package security

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/internal/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestCorsMiddlewareValidatesAPIOrigins(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "https://allowed.example")

	tests := []struct {
		name            string
		origin          string
		wantStatus      int
		wantAllowOrigin string
	}{
		{
			name:       "allows API requests without Origin",
			wantStatus: http.StatusOK,
		},
		{
			name:            "allows same host Origin",
			origin:          "https://api.example",
			wantStatus:      http.StatusOK,
			wantAllowOrigin: "https://api.example",
		},
		{
			name:            "allows configured Origin",
			origin:          "https://allowed.example",
			wantStatus:      http.StatusOK,
			wantAllowOrigin: "https://allowed.example",
		},
		{
			name:       "rejects unlisted Origin",
			origin:     "https://evil.example",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := performCORSRequest(router, http.MethodGet, "/api/ping", "api.example", tt.origin)

			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, tt.wantStatus)
			}
			if got := response.Header().Get("Access-Control-Allow-Origin"); got != tt.wantAllowOrigin {
				t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, tt.wantAllowOrigin)
			}
		})
	}
}

func TestCorsMiddlewareAllowsAPIKeyRequestsFromAnyOrigin(t *testing.T) {
	setupCORSConfigDB(t, "123456789012")
	router := setupCORSRouter(true, "")

	request := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	request.Host = "api.example"
	request.Header.Set("Origin", "https://evil.example")
	request.Header.Set("Authorization", "Bearer 123456789012")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "https://evil.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "https://evil.example")
	}
}

func TestCorsMiddlewareHandlesAPIPreflight(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "https://allowed.example")

	allowed := performCORSRequest(router, http.MethodOptions, "/api/ping", "api.example", "https://allowed.example")
	if allowed.Code != http.StatusNoContent {
		t.Fatalf("allowed preflight status = %d, want %d", allowed.Code, http.StatusNoContent)
	}
	if got := allowed.Header().Get("Access-Control-Allow-Origin"); got != "https://allowed.example" {
		t.Fatalf("allowed preflight Access-Control-Allow-Origin = %q", got)
	}

	rejected := performCORSRequest(router, http.MethodOptions, "/api/ping", "api.example", "https://evil.example")
	if rejected.Code != http.StatusForbidden {
		t.Fatalf("rejected preflight status = %d, want %d", rejected.Code, http.StatusForbidden)
	}
}

func TestCorsMiddlewareAllowsAuthorizationPreflightFromAnyOrigin(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "")

	request := httptest.NewRequest(http.MethodOptions, "/api/ping", nil)
	request.Host = "api.example"
	request.Header.Set("Origin", "https://evil.example")
	request.Header.Set("Access-Control-Request-Headers", "authorization")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "https://evil.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "https://evil.example")
	}
	if got := response.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want empty", got)
	}
}

func TestCorsMiddlewareDisabledSkipsAPIValidation(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(false, "")

	response := performCORSRequest(router, http.MethodGet, "/api/ping", "api.example", "https://evil.example")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want empty", got)
	}
}

func TestCorsMiddlewareSkipsNonAPIPaths(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "")

	response := performCORSRequest(router, http.MethodGet, "/public", "api.example", "https://evil.example")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want empty", got)
	}
}

func TestCorsMiddlewareHandlesOAuthWellKnownPaths(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "https://allowed.example")
	for _, p := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/api/mcp",
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/api/mcp",
		"/.well-known/openid-configuration",
		"/.well-known/openid-configuration/api/mcp",
		"/api/mcp",
		"/api/mcp/oauth/register",
		"/api/mcp/oauth/token",
		"/api/mcp/oauth/revoke",
		"/api/mcp/oauth/authorize/info",
		"/api/mcp/oauth/decision",
	} {
		router.GET(p, func(c *gin.Context) { c.String(http.StatusOK, "ok") })
		router.POST(p, func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	}

	// Same/allowlisted origin keeps Access-Control-Allow-Credentials: true.
	allowed := performCORSRequest(router, http.MethodGet, "/.well-known/oauth-protected-resource", "api.example", "https://allowed.example")
	if allowed.Code != http.StatusOK || allowed.Header().Get("Access-Control-Allow-Origin") != "https://allowed.example" {
		t.Fatalf("allowed well-known CORS = %d origin=%q", allowed.Code, allowed.Header().Get("Access-Control-Allow-Origin"))
	}
	if allowed.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("allowlisted origin should retain credentials header, got %q", allowed.Header().Get("Access-Control-Allow-Credentials"))
	}

	// Non-cookie public OAuth & MCP endpoints allow external origins without credentials and expose WWW-Authenticate.
	externalOrigin := "https://gemini.google.com"
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/.well-known/oauth-protected-resource"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/api/mcp"},
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/oauth-authorization-server/api/mcp"},
		{http.MethodGet, "/.well-known/openid-configuration"},
		{http.MethodGet, "/.well-known/openid-configuration/api/mcp"},
		{http.MethodGet, "/api/mcp"},
		{http.MethodPost, "/api/mcp"},
		{http.MethodPost, "/api/mcp/oauth/register"},
		{http.MethodPost, "/api/mcp/oauth/token"},
		{http.MethodPost, "/api/mcp/oauth/revoke"},
	} {
		resp := performCORSRequest(router, tc.method, tc.path, "api.example", externalOrigin)
		if resp.Code != http.StatusOK {
			t.Fatalf("%s %s with external origin = %d, want 200", tc.method, tc.path, resp.Code)
		}
		if got := resp.Header().Get("Access-Control-Allow-Origin"); got != externalOrigin {
			t.Fatalf("%s %s Access-Control-Allow-Origin = %q, want %q", tc.method, tc.path, got, externalOrigin)
		}
		if got := resp.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("%s %s Access-Control-Allow-Credentials = %q, want empty", tc.method, tc.path, got)
		}
		if got := resp.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "WWW-Authenticate") {
			t.Fatalf("%s %s Access-Control-Expose-Headers = %q, missing WWW-Authenticate", tc.method, tc.path, got)
		}

		preflight := performCORSRequest(router, http.MethodOptions, tc.path, "api.example", externalOrigin)
		if preflight.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS %s with external origin = %d, want 204", tc.path, preflight.Code)
		}
		if got := preflight.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("OPTIONS %s Access-Control-Allow-Credentials = %q, want empty", tc.path, got)
		}
	}

	// Cookie-dependent consent endpoints MUST continue rejecting unknown origins.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/mcp/oauth/authorize/info"},
		{http.MethodPost, "/api/mcp/oauth/decision"},
		{http.MethodOptions, "/api/mcp/oauth/decision"},
	} {
		resp := performCORSRequest(router, tc.method, tc.path, "api.example", externalOrigin)
		if resp.Code != http.StatusForbidden {
			t.Fatalf("%s %s with unknown origin = %d, want 403", tc.method, tc.path, resp.Code)
		}
	}
}

func setupCORSRouter(enabled bool, allowlist string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(NewCorsController(enabled, allowlist).Middleware())
	router.GET("/api/ping", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	router.GET("/public", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	return router
}

func setupCORSConfigDB(t *testing.T, apiKey string) {
	t.Helper()

	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlite test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	config.SetDb(db)
	if apiKey != "" {
		if err := config.Set(config.ApiKeyKey, apiKey); err != nil {
			t.Fatalf("set api key: %v", err)
		}
	}
}

func performCORSRequest(handler http.Handler, method, path, host, origin string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	request.Host = host
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestCorsAllowsMCPHeadersOnAuthorizationPreflight(t *testing.T) {
	setupCORSConfigDB(t, "")
	router := setupCORSRouter(true, "")
	router.POST("/api/mcp", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	req := httptest.NewRequest(http.MethodOptions, "/api/mcp", nil)
	req.Host = "panel.example"
	req.Header.Set("Origin", "https://claude.ai")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type, MCP-Protocol-Version, Mcp-Session-Id")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", resp.Code)
	}
	allowHeaders := resp.Header().Get("Access-Control-Allow-Headers")
	for _, want := range []string{"Mcp-Session-Id", "MCP-Protocol-Version", "Last-Event-ID"} {
		if !strings.Contains(allowHeaders, want) {
			t.Fatalf("Access-Control-Allow-Headers = %q, missing %s", allowHeaders, want)
		}
	}
	exposeHeaders := resp.Header().Get("Access-Control-Expose-Headers")
	for _, want := range []string{"Mcp-Session-Id", "MCP-Protocol-Version"} {
		if !strings.Contains(exposeHeaders, want) {
			t.Fatalf("Access-Control-Expose-Headers = %q, missing %s", exposeHeaders, want)
		}
	}
}
