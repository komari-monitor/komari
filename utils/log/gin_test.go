package logger

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGinLoggerLogsMCPGet405AsInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var buf bytes.Buffer
	prev := defaultLogger
	defaultLogger = slog.New(NewConsoleHandler(&buf, slog.LevelDebug))
	t.Cleanup(func() { defaultLogger = prev })

	r := gin.New()
	r.Use(GinLogger())
	r.GET("/api/mcp", func(c *gin.Context) { c.Status(http.StatusMethodNotAllowed) })
	r.POST("/api/mcp", func(c *gin.Context) { c.Status(http.StatusMethodNotAllowed) })

	wGet := httptest.NewRecorder()
	r.ServeHTTP(wGet, httptest.NewRequest(http.MethodGet, "/api/mcp", nil))
	if wGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/mcp status = %d, want 405", wGet.Code)
	}

	wPost := httptest.NewRecorder()
	r.ServeHTTP(wPost, httptest.NewRequest(http.MethodPost, "/api/mcp", nil))
	if wPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/mcp status = %d, want 405", wPost.Code)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 log lines, got %d: %q", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "[INFO/GIN]") || !strings.Contains(lines[0], "405 GET /api/mcp") {
		t.Fatalf("expected GET /api/mcp 405 logged as INFO, got %q", lines[0])
	}
	if !strings.Contains(lines[1], "[WARN/GIN]") || !strings.Contains(lines[1], "405 POST /api/mcp") {
		t.Fatalf("expected POST /api/mcp 405 logged as WARN, got %q", lines[1])
	}
}
