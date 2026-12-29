package jsonrpc

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
)

func TestRPC2PostEnforcesBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/rpc2", OnRpcRequest)

	// Anonymous caller exceeding maxAnonymousRPCRequestBodyBytes gets 413.
	oversizedAnon := `{"jsonrpc":"2.0","id":1,"method":"rpc.ping","params":{"pad":"` +
		strings.Repeat("x", int(maxAnonymousRPCRequestBodyBytes)+1024) + `"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/rpc2", strings.NewReader(oversizedAnon))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("anonymous oversized POST /api/rpc2 = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}

	// Authenticated caller with payload larger than anonymous limit (e.g. 128 KiB) is allowed.
	authRouter := gin.New()
	authRouter.Use(func(c *gin.Context) {
		api.SetPrincipal(c, rpc.NewUserPrincipal("admin-1"))
		c.Next()
	})
	authRouter.POST("/api/rpc2", OnRpcRequest)

	authPayload := `{"jsonrpc":"2.0","id":2,"method":"rpc.ping","params":{"pad":"` +
		strings.Repeat("y", int(maxAnonymousRPCRequestBodyBytes)+32*1024) + `"}}`
	authRec := httptest.NewRecorder()
	authReq := httptest.NewRequest(http.MethodPost, "/api/rpc2", strings.NewReader(authPayload))
	authReq.Header.Set("Content-Type", "application/json")
	authRouter.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated 96KiB POST /api/rpc2 = %d, want 200 (body=%s)", authRec.Code, authRec.Body.String())
	}
}

func TestRPC2WebSocketEnforcesReadLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/rpc2", OnRpcRequest)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/rpc2"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{srv.URL}})
	if err != nil {
		t.Fatalf("dial /api/rpc2 failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Valid small request works.
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"method":"rpc.ping"}`)); err != nil {
		t.Fatalf("write small frame: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err := conn.ReadMessage(); err != nil || !strings.Contains(string(msg), `"result"`) {
		t.Fatalf("small rpc2 ws reply = (%q, %v), want result", string(msg), err)
	}

	// Oversized frame for anonymous caller triggers read limit disconnect.
	oversized := `{"jsonrpc":"2.0","id":2,"method":"rpc.ping","params":{"pad":"` +
		strings.Repeat("z", int(maxAnonymousRPCWSFrameBytes)+4096) + `"}}`
	_ = conn.WriteMessage(websocket.TextMessage, []byte(oversized))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected connection close after sending oversized frame to anonymous /api/rpc2 WS")
	}
}

func TestBridgeBindEnforcesBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/bridged", Bind("rpc.ping"))

	huge := bytes.Repeat([]byte("a"), int(maxRPCRequestBodyBytes)+1024)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bridged", bytes.NewReader(huge))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("bridged oversized POST = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
}
