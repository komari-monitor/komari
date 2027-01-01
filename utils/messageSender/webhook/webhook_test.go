package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/komari-monitor/komari/utils/messageSender"
)

func TestGETWebhookEncodesPlaceholders(t *testing.T) {
	const title = "Expire"
	// Rendered from the default notification template.
	const message = "⏳⏳⏳\nEvent: Expire\nClients: \nMessage: • Web & DB #1 (5d)\n• 50% off+/?=\n\nTime: 2026-12-31 08:00:00"

	tests := []struct {
		name string
		path string
		read func(*http.Request) (gotTitle, gotMessage string)
	}{
		{
			name: "query",
			path: "/push?title={{title}}&body={{message}}&group=komari",
			read: func(r *http.Request) (string, string) {
				if got := r.URL.Query().Get("group"); got != "komari" {
					t.Errorf("group = %q, want komari", got)
				}
				return r.URL.Query().Get("title"), r.URL.Query().Get("body")
			},
		},
		{
			name: "path",
			path: "/key/{{title}}/{{message}}",
			read: func(r *http.Request) (string, string) {
				gotTitle, gotMessage, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/key/"), "/")
				return gotTitle, gotMessage
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				called = true
				gotTitle, gotMessage := tc.read(r)
				if gotTitle != title {
					t.Errorf("title = %q, want %q", gotTitle, title)
				}
				if gotMessage != message {
					t.Errorf("message = %q, want %q", gotMessage, message)
				}
			}))
			defer server.Close()

			err := (&WebhookSender{}).Send(context.Background(),
				messageSender.Notification{Title: title, Message: message},
				map[string]any{"url": server.URL + tc.path, "method": "GET"})
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			if !called {
				t.Fatal("webhook was not called")
			}
		})
	}
}
