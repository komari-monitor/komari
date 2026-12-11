package plugin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/komari-monitor/komari/web/connection"
)

type discardResponseWriter struct {
	header http.Header
	status int
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(code int)        { w.status = code }

func BenchmarkWrapHandlerNoHooks(b *testing.B) {
	m := &Manager{
		instances: make(map[string]*Instance),
		routes:    make(map[string]map[string]bool),
		logs:      make(map[string]*LogBuffer),
	}
	handler := m.htmlInjectHandler(m.wrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	req := httptest.NewRequest(http.MethodGet, "/api/nodes", nil)
	rw := &discardResponseWriter{header: make(http.Header)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		handler.ServeHTTP(rw, req)
	}
}

func BenchmarkOnMessageNoHooks(b *testing.B) {
	m := &Manager{
		instances: make(map[string]*Instance),
		routes:    make(map[string]map[string]bool),
		logs:      make(map[string]*LogBuffer),
	}
	info := &connection.ConnInfo{ID: 1, Path: "/api/clients/v2/rpc", RemoteIP: "127.0.0.1"}
	payload := []byte(`{"jsonrpc":"2.0","method":"agent.report"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, drop := m.OnMessage(info, 1, payload)
		if drop {
			b.Fatal("unexpected drop")
		}
	}
}
