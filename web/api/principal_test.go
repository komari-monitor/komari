package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
)

// TestMain wires a shared in-memory SQLite database for identity tests.
func TestMain(m *testing.M) {
	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = "file:komari_web_api_test?mode=memory&cache=shared"
	db := dbcore.GetDBInstance()
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	m.Run()
}

// resetIdentityState clears every table IdentifyPrincipal reads from so each
// test observes only the credentials it creates.
func resetIdentityState(t *testing.T) {
	t.Helper()
	accounts.ResetAllSecurityRateLimits()
	accounts.RevokeAllStepUps()
	db := dbcore.GetDBInstance()
	for _, model := range []any{
		&models.User{},
		&models.Session{},
		&models.Client{},
		&models.TwoFactorRecoveryCode{},
		&models.APIKey{},
	} {
		if err := db.Where("1 = 1").Delete(model).Error; err != nil {
			t.Fatalf("reset %T: %v", model, err)
		}
	}
	if err := config.Set(config.ApiKeyKey, ""); err != nil {
		t.Fatalf("reset api key: %v", err)
	}
	t.Cleanup(func() {
		db := dbcore.GetDBInstance()
		for _, model := range []any{
			&models.User{},
			&models.Session{},
			&models.Client{},
			&models.TwoFactorRecoveryCode{},
			&models.APIKey{},
		} {
			_ = db.Where("1 = 1").Delete(model).Error
		}
	})
}

const testAPIKey = "0123456789abcdef"

func newIdentityRequest(t *testing.T, mutate func(*http.Request)) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Host = "komari.example"
	if mutate != nil {
		mutate(req)
	}
	c.Request = req
	return c
}

func createUserWithSession(t *testing.T, username string) (userUUID, session string) {
	t.Helper()
	user, err := accounts.CreateAccount(username, "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	session, err = accounts.CreateSession(user.UUID, 3600, "test-agent", "127.0.0.1", "password")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return user.UUID, session
}

func createClientWithToken(t *testing.T, uuid, token string) {
	t.Helper()
	if err := dbcore.GetDBInstance().Create(&models.Client{UUID: uuid, Token: token}).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
}

// TestIdentifyPrincipalPrecedence pins the identity precedence documented in
// principal.go: API Key > Session > Client Token > Anonymous. Getting this
// order wrong is a privilege-escalation bug, so every pair is exercised.
func TestIdentifyPrincipalPrecedence(t *testing.T) {
	resetIdentityState(t)
	if err := config.Set(config.ApiKeyKey, testAPIKey); err != nil {
		t.Fatalf("set api key: %v", err)
	}
	userUUID, session := createUserWithSession(t, "admin-user")
	createClientWithToken(t, "client-uuid", "agent-token")

	tests := []struct {
		name      string
		mutate    func(*http.Request)
		wantType  rpc.PrincipalType
		wantRole  string
		wantUUID  string
		wantNotID string
	}{
		{
			name:     "anonymous",
			wantType: rpc.PrincipalAnonymous,
			wantRole: rpc.RoleGuest,
		},
		{
			name: "api key only",
			mutate: func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+testAPIKey)
			},
			wantType: rpc.PrincipalAPIKey,
			wantRole: rpc.RoleAdmin,
		},
		{
			name: "session only",
			mutate: func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "session_token", Value: session})
			},
			wantType: rpc.PrincipalUser,
			wantRole: rpc.RoleAdmin,
			wantUUID: userUUID,
		},
		{
			name: "client token via query only",
			mutate: func(r *http.Request) {
				q := r.URL.Query()
				q.Set("token", "agent-token")
				r.URL.RawQuery = q.Encode()
			},
			wantType: rpc.PrincipalAgent,
			wantRole: rpc.RoleClient,
			wantUUID: "client-uuid",
		},
		{
			name: "api key outranks session and client token",
			mutate: func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+testAPIKey)
				r.AddCookie(&http.Cookie{Name: "session_token", Value: session})
				q := r.URL.Query()
				q.Set("token", "agent-token")
				r.URL.RawQuery = q.Encode()
			},
			wantType: rpc.PrincipalAPIKey,
			wantRole: rpc.RoleAdmin,
		},
		{
			name: "session outranks client token",
			mutate: func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "session_token", Value: session})
				q := r.URL.Query()
				q.Set("token", "agent-token")
				r.URL.RawQuery = q.Encode()
			},
			wantType: rpc.PrincipalUser,
			wantRole: rpc.RoleAdmin,
			wantUUID: userUUID,
		},
		{
			name: "invalid session falls through to client token",
			mutate: func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "session_token", Value: "forged-session"})
				q := r.URL.Query()
				q.Set("token", "agent-token")
				r.URL.RawQuery = q.Encode()
			},
			wantType: rpc.PrincipalAgent,
			wantRole: rpc.RoleClient,
			wantUUID: "client-uuid",
		},
		{
			name: "invalid api key does not authenticate",
			mutate: func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer wrong-key-value")
			},
			wantType: rpc.PrincipalAnonymous,
			wantRole: rpc.RoleGuest,
		},
		{
			name: "unknown client token is anonymous",
			mutate: func(r *http.Request) {
				q := r.URL.Query()
				q.Set("token", "unknown-token")
				r.URL.RawQuery = q.Encode()
			},
			wantType: rpc.PrincipalAnonymous,
			wantRole: rpc.RoleGuest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newIdentityRequest(t, tt.mutate)
			p := IdentifyPrincipal(c)

			if p.Type != tt.wantType {
				t.Fatalf("principal type = %v, want %v", p.Type, tt.wantType)
			}
			if got := p.PrimaryRole(); got != tt.wantRole {
				t.Fatalf("role = %q, want %q", got, tt.wantRole)
			}
			if tt.wantUUID != "" && p.UserUUID+p.ClientUUID != tt.wantUUID {
				t.Fatalf("principal uuid = %q/%q, want %q", p.UserUUID, p.ClientUUID, tt.wantUUID)
			}
		})
	}
}

// TestIdentifyPrincipalRejectsShortAPIKeyConfig guards the minimum-length rule
// in isApiKeyValid: a short configured key must never authenticate.
func TestIdentifyPrincipalRejectsShortAPIKeyConfig(t *testing.T) {
	resetIdentityState(t)
	if err := config.Set(config.ApiKeyKey, "short"); err != nil {
		t.Fatalf("set api key: %v", err)
	}
	c := newIdentityRequest(t, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer short")
	})
	if p := IdentifyPrincipal(c); p.Type != rpc.PrincipalAnonymous {
		t.Fatalf("short api key authenticated as %v, want anonymous", p.Type)
	}
}

// TestIdentifyPrincipalDoesNotAcceptBareAPIKey ensures the Authorization
// header must carry the "Bearer " prefix.
func TestIdentifyPrincipalDoesNotAcceptBareAPIKey(t *testing.T) {
	resetIdentityState(t)
	if err := config.Set(config.ApiKeyKey, testAPIKey); err != nil {
		t.Fatalf("set api key: %v", err)
	}
	c := newIdentityRequest(t, func(r *http.Request) {
		r.Header.Set("Authorization", testAPIKey)
	})
	if p := IdentifyPrincipal(c); p.Type != rpc.PrincipalAnonymous {
		t.Fatalf("bare api key authenticated as %v, want anonymous", p.Type)
	}
}

// TestExtractClientTokenSources documents every place a client token may
// arrive. The body path must restore the request body for later handlers.
func TestExtractClientTokenSources(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*http.Request)
		want   string
	}{
		{
			name: "query token",
			mutate: func(r *http.Request) {
				q := r.URL.Query()
				q.Set("token", "from-query")
				r.URL.RawQuery = q.Encode()
			},
			want: "from-query",
		},
		{
			name: "query Authorization (rpc2 convention)",
			mutate: func(r *http.Request) {
				q := r.URL.Query()
				q.Set("Authorization", "from-auth-query")
				r.URL.RawQuery = q.Encode()
			},
			want: "from-auth-query",
		},
		{
			name: "json body on POST",
			mutate: func(r *http.Request) {
				r.Method = http.MethodPost
				r.Body = io.NopCloser(strings.NewReader(`{"token":"from-body"}`))
			},
			want: "from-body",
		},
		{
			name: "GET ignores body",
			mutate: func(r *http.Request) {
				r.Body = io.NopCloser(strings.NewReader(`{"token":"ignored"}`))
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newIdentityRequest(t, tt.mutate)
			if got := extractClientToken(c); got != tt.want {
				t.Fatalf("extractClientToken = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestExtractClientTokenRestoresBody verifies a handler downstream can still
// read the body after identity extraction consumed it.
func TestExtractClientTokenRestoresBody(t *testing.T) {
	const body = `{"token":"from-body","other":"kept"}`
	c := newIdentityRequest(t, func(r *http.Request) {
		r.Method = http.MethodPost
		r.Body = io.NopCloser(strings.NewReader(body))
	})
	if got := extractClientToken(c); got != "from-body" {
		t.Fatalf("token = %q", got)
	}
	restored, err := io.ReadAll(c.Request.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if string(restored) != body {
		t.Fatalf("restored body = %q, want %q", restored, body)
	}
}

type countingReadCloser struct {
	r      io.Reader
	readN  int64
	closed bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.readN += int64(n)
	return n, err
}

func (c *countingReadCloser) Close() error {
	c.closed = true
	return nil
}

// TestExtractClientTokenCapsBodyReadAndPreservesStream ensures IdentityMiddleware
// never buffers unbounded non-GET bodies into memory and still preserves the
// complete stream for downstream handlers.
func TestExtractClientTokenCapsBodyReadAndPreservesStream(t *testing.T) {
	oversized := `{"token":"too-large","pad":"` + strings.Repeat("a", int(maxClientTokenBodyBytes)+128*1024) + `"}`
	src := &countingReadCloser{r: strings.NewReader(oversized)}
	c := newIdentityRequest(t, func(r *http.Request) {
		r.Method = http.MethodPost
		r.ContentLength = -1 // simulate chunked / unknown length body
		r.Body = src
	})

	if got := extractClientToken(c); got != "" {
		t.Fatalf("extractClientToken on oversized body = %q, want empty", got)
	}
	if src.readN > maxClientTokenBodyBytes+1 {
		t.Fatalf("extractClientToken read %d bytes, want at most %d", src.readN, maxClientTokenBodyBytes+1)
	}

	restored, err := io.ReadAll(c.Request.Body)
	if err != nil {
		t.Fatalf("read restored oversized body: %v", err)
	}
	if err := c.Request.Body.Close(); err != nil {
		t.Fatalf("close restored body: %v", err)
	}
	if !src.closed {
		t.Fatal("underlying body Close() was not forwarded")
	}
	if string(restored) != oversized {
		t.Fatalf("restored body length = %d, want %d", len(restored), len(oversized))
	}

	// Non-JSON content types, compressed bodies, and known-oversized Content-Length
	// must not read a single byte from the body stream.
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{
			name: "octet-stream",
			mutate: func(r *http.Request) {
				r.Header.Set("Content-Type", "application/octet-stream")
			},
		},
		{
			name: "multipart upload",
			mutate: func(r *http.Request) {
				r.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
			},
		},
		{
			name: "gzip encoded",
			mutate: func(r *http.Request) {
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Content-Encoding", "gzip")
			},
		},
		{
			name: "known oversized content-length",
			mutate: func(r *http.Request) {
				r.ContentLength = maxClientTokenBodyBytes + 1
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &countingReadCloser{r: strings.NewReader(`{"token":"should-not-read"}`)}
			ctx := newIdentityRequest(t, func(r *http.Request) {
				r.Method = http.MethodPost
				r.Body = reader
				tc.mutate(r)
			})
			if got := extractClientToken(ctx); got != "" {
				t.Fatalf("token = %q, want empty", got)
			}
			if reader.readN != 0 {
				t.Fatalf("read %d bytes from body, want 0", reader.readN)
			}
		})
	}
}

// TestGetPrincipalRoundTrip covers the context helpers used by downstream
// handlers and the RPC boundary.
func TestGetPrincipalRoundTrip(t *testing.T) {
	c := newIdentityRequest(t, nil)
	if p := GetPrincipal(c); p != nil {
		t.Fatalf("principal before SetPrincipal = %v, want nil", p)
	}
	want := rpc.NewUserPrincipal("user-uuid")
	SetPrincipal(c, want)
	if got := GetPrincipal(c); got != want {
		t.Fatalf("principal = %v, want %v", got, want)
	}
}

// TestRequireRoleRejectsAndAllows pins the declarative role gate.
func TestRequireRoleRejectsAndAllows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name       string
		role       string
		allowed    []string
		wantStatus int
	}{
		{"admin allowed", RoleAdmin, []string{RoleAdmin}, http.StatusOK},
		{"guest rejected from admin", RoleGuest, []string{RoleAdmin}, http.StatusUnauthorized},
		{"missing role defaults to guest", "", []string{RoleAdmin}, http.StatusUnauthorized},
		{"empty role defaults to guest and is allowed", "", []string{RoleGuest}, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				if tt.role != "" {
					c.Set("role", tt.role)
				}
				c.Next()
			})
			router.Use(RequireRole(tt.allowed...))
			router.GET("/admin/thing", func(c *gin.Context) { c.Status(http.StatusOK) })

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/thing", nil))
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
		})
	}
}

func TestIdentifyPrincipalWithDBAPIKeyAndScopeMiddleware(t *testing.T) {
	resetIdentityState(t)
	user, err := accounts.CreateAccount("scoped-owner", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	created, rawSecret, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Nodes Reader",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	c := newIdentityRequest(t, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+rawSecret)
	})
	p := IdentifyPrincipal(c)
	if p.Type != rpc.PrincipalAPIKey || p.APIKeyID != created.ID || p.APIKeyName != "Nodes Reader" {
		t.Fatalf("unexpected principal: %+v", p)
	}

	runWithPrincipal := func(principal *rpc.Principal, mw gin.HandlerFunc) int {
		gin.SetMode(gin.TestMode)
		router := gin.New()
		router.Use(func(ctx *gin.Context) {
			SetPrincipal(ctx, principal)
			ctx.Next()
		})
		router.Use(mw)
		router.GET("/test", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))
		return rec.Code
	}

	if code := runWithPrincipal(p, RequireScope(rpc.ScopeNodesRead)); code != http.StatusOK {
		t.Fatalf("RequireScope(nodes:read) = %d, want 200", code)
	}
	if code := runWithPrincipal(p, RequireScope(rpc.ScopeSystemWrite)); code != http.StatusForbidden {
		t.Fatalf("RequireScope(system:write) = %d, want 403", code)
	}
	if code := runWithPrincipal(p, RequireUserSession()); code != http.StatusForbidden {
		t.Fatalf("RequireUserSession(api_key) = %d, want 403", code)
	}
	userP := rpc.NewUserPrincipal(user.UUID)
	if code := runWithPrincipal(userP, RequireScope(rpc.ScopeSystemWrite)); code != http.StatusOK {
		t.Fatalf("RequireScope(user) = %d, want 200", code)
	}
	if code := runWithPrincipal(userP, RequireUserSession()); code != http.StatusOK {
		t.Fatalf("RequireUserSession(user) = %d, want 200", code)
	}
}
