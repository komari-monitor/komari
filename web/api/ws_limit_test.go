package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func TestGetClientsEnforcesWebSocketReadLimit(t *testing.T) {
	resetIdentityState(t)
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.GET("/api/clients", GetClients)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/clients"
	headers := http.Header{"Origin": []string{srv.URL}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("dial /api/clients failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Normal command succeeds.
	if err := conn.WriteMessage(websocket.TextMessage, []byte("get")); err != nil {
		t.Fatalf("write normal message: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err := conn.ReadMessage(); err != nil || !strings.Contains(string(msg), `"status":"success"`) {
		t.Fatalf("normal get reply = (%q, %v), want success JSON", string(msg), err)
	}

	// Oversized frame must cause server to drop the connection via SetReadLimit.
	oversized := strings.Repeat("A", int(publicClientsWSMaxFrameBytes)+1024)
	_ = conn.WriteMessage(websocket.TextMessage, []byte(oversized))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected connection close after sending oversized frame to /api/clients")
	}
}
