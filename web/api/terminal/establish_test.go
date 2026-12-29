package terminal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
)

func TestEstablishConnectionRejectsNonAgentAndWrongAgent(t *testing.T) {
	resetTerminalSessions(t)
	resetTerminatedSessions(t)
	gin.SetMode(gin.TestMode)

	browserSafe, browserClient := newControlPair(t)
	origAgentSafe, origAgentClient := newControlPair(t)
	t.Cleanup(func() { _ = browserClient.Close() })
	t.Cleanup(func() { _ = origAgentClient.Close() })

	session := newSession(t, "sess-active", "owner-uuid", "client-a")
	session.Browser = browserSafe
	session.Agent = origAgentSafe

	TerminalSessionsMutex.Lock()
	recordTerminatedSessionLocked("sess-terminated", "client-a")
	TerminalSessionsMutex.Unlock()

	if peekTerminatedSession("sess-terminated", false, "") {
		t.Fatal("peekTerminatedSession must fail closed when unauthenticated")
	}
	if peekTerminatedSession("sess-terminated", true, "") {
		t.Fatal("peekTerminatedSession must fail closed when authUUID is empty")
	}

	cases := []struct {
		name       string
		sessionID  string
		setup      func(*gin.Context)
		wantStatus int
	}{
		{
			name:       "unauthenticated caller rejected",
			sessionID:  "sess-active",
			setup:      func(c *gin.Context) {},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:      "read-only api key without client_uuid rejected",
			sessionID: "sess-active",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleAdmin)
				api.SetPrincipal(c, rpc.NewScopedAPIKeyPrincipal("k-ro", "ro", []string{rpc.ScopeSystemRead}))
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:      "non-agent principal with spoofed client_uuid rejected",
			sessionID: "sess-active",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleAdmin)
				c.Set("client_uuid", "client-a")
				api.SetPrincipal(c, rpc.NewScopedAPIKeyPrincipal("k-ro", "ro", []string{rpc.ScopeSystemRead}))
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:      "mismatched agent principal rejected",
			sessionID: "sess-active",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleClient)
				c.Set("client_uuid", "client-a")
				api.SetPrincipal(c, rpc.NewAgentPrincipal("client-b"))
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:      "different agent rejected with 404",
			sessionID: "sess-active",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleClient)
				c.Set("client_uuid", "client-b")
				api.SetPrincipal(c, rpc.NewAgentPrincipal("client-b"))
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:      "read-only api key cannot probe terminated session",
			sessionID: "sess-terminated",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleAdmin)
				api.SetPrincipal(c, rpc.NewScopedAPIKeyPrincipal("k-ro", "ro", []string{rpc.ScopeSystemRead}))
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:      "different agent cannot consume terminated session",
			sessionID: "sess-terminated",
			setup: func(c *gin.Context) {
				c.Set("role", api.RoleClient)
				c.Set("client_uuid", "client-b")
				api.SetPrincipal(c, rpc.NewAgentPrincipal("client-b"))
			},
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/clients/terminal?id="+tc.sessionID, nil)
			tc.setup(c)

			EstablishConnection(c)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	TerminalSessionsMutex.Lock()
	gotAgent := TerminalSessions["sess-active"].Agent
	TerminalSessionsMutex.Unlock()
	if gotAgent != origAgentSafe {
		t.Fatal("active session agent connection was modified by unauthorized caller")
	}
	if !peekTerminatedSession("sess-terminated", true, "client-a") {
		t.Fatal("terminated session entry was unexpectedly consumed by unauthorized caller")
	}
}

func TestEstablishConnectionAllowsOwningAgentOverWebSocket(t *testing.T) {
	resetTerminalSessions(t)
	resetTerminatedSessions(t)
	gin.SetMode(gin.TestMode)

	browserSafe, browserClient := newControlPair(t)
	t.Cleanup(func() { _ = browserClient.Close() })

	session := newSession(t, "sess-owner-ok", "owner-uuid", "client-a")
	session.Browser = browserSafe

	TerminalSessionsMutex.Lock()
	recordTerminatedSessionLocked("sess-owner-term", "client-a")
	TerminalSessionsMutex.Unlock()

	router := gin.New()
	router.GET("/api/clients/terminal", func(c *gin.Context) {
		c.Set("role", api.RoleClient)
		c.Set("client_uuid", "client-a")
		api.SetPrincipal(c, rpc.NewAgentPrincipal("client-a"))
		EstablishConnection(c)
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Owning agent attaches to active session, browser receives ready, and data forwards.
	agentConn, resp, err := websocket.DefaultDialer.Dial(wsBase+"/api/clients/terminal?token=tok&id=sess-owner-ok", nil)
	if err != nil {
		t.Fatalf("owning agent dial failed: %v (resp=%v)", err, resp)
	}
	t.Cleanup(func() { _ = agentConn.Close() })
	if frame := readControlFrame(t, browserClient); frame.Type != controlTypeReady {
		t.Fatalf("browser frame = %q, want %q", frame.Type, controlTypeReady)
	}
	if err := agentConn.WriteMessage(websocket.BinaryMessage, []byte("hello-from-agent")); err != nil {
		t.Fatalf("agent write failed: %v", err)
	}
	msgType, payload, err := browserClient.ReadMessage()
	if err != nil || msgType != websocket.BinaryMessage || string(payload) != "hello-from-agent" {
		t.Fatalf("browser received (%d, %q, %v), want binary %q", msgType, string(payload), err, "hello-from-agent")
	}

	// 2. Owning agent reconnecting to a terminated session receives terminate and consumes entry.
	termConn, resp, err := websocket.DefaultDialer.Dial(wsBase+"/api/clients/terminal?token=tok&id=sess-owner-term", nil)
	if err != nil {
		t.Fatalf("owning agent terminated-session dial failed: %v (resp=%v)", err, resp)
	}
	t.Cleanup(func() { _ = termConn.Close() })
	if frame := readControlFrame(t, termConn); frame.Type != controlTypeTerminate {
		t.Fatalf("terminated agent frame = %q, want %q", frame.Type, controlTypeTerminate)
	}
	if peekTerminatedSession("sess-owner-term", true, "client-a") {
		t.Fatal("terminated session entry should be consumed after notifying owning agent")
	}
}
