package terminal

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestForwardTerminalRelaysMetaControlFrame(t *testing.T) {
	resetTerminalSessions(t)

	browserSafeConn, browserClient := newControlPair(t)
	agentSafeConn, agentClient := newControlPair(t)
	t.Cleanup(func() { _ = browserClient.Close() })
	t.Cleanup(func() { _ = agentClient.Close() })

	session := newSession(t, "session-meta", "owner-uuid", "client-a")
	session.Browser = browserSafeConn
	session.Agent = agentSafeConn
	session.RequesterIp = "127.0.0.1"

	go ForwardTerminal("session-meta", browserSafeConn, agentSafeConn)
	time.Sleep(50 * time.Millisecond)

	const metaPayload = `{"type":"meta","meta":{"pid":44482,"shell":"/bin/bash","cmdline":"/bin/bash --init-file /tmp/si.sh","fg_pid":44499,"fg_process":"sleep","cwd":"/var/log","shell_integration":true}}`
	writeFrame(t, agentClient, metaPayload)

	_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, data, err := browserClient.ReadMessage()
	if err != nil {
		t.Fatalf("browser read meta failed: %v", err)
	}
	if msgType != websocket.TextMessage || string(data) != metaPayload {
		t.Fatalf("browser got (%d, %q), want text %q", msgType, string(data), metaPayload)
	}
}

func TestParseShellIntegrationQueryAndSessionDefault(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"", true},
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{"0", false},
		{"false", false},
		{"FALSE", false},
		{"off", false},
		{"no", false},
	}
	for _, tc := range cases {
		if got := parseShellIntegrationQuery(tc.raw); got != tc.want {
			t.Fatalf("parseShellIntegrationQuery(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	resetTerminalSessions(t)
	sNil := newSession(t, "s-nil", "u", "c")
	if !sessionShellIntegrationEnabled("s-nil") || !sNil.shellIntegrationEnabled() {
		t.Fatal("expected nil ShellIntegration to default to true")
	}

	disabled := false
	sOff := newSession(t, "s-off", "u", "c")
	sOff.ShellIntegration = &disabled
	if sessionShellIntegrationEnabled("s-off") {
		t.Fatal("expected explicit false ShellIntegration to return false")
	}
}
