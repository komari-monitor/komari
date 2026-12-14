package terminal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestTerminalDefaultRetentionIsThirtyMinutesAndCustomClamping(t *testing.T) {
	if terminalSessionRetention != 30*time.Minute {
		t.Fatalf("terminalSessionRetention = %s, want 30m", terminalSessionRetention)
	}
	cases := []struct {
		query string
		want  time.Duration
	}{
		{"", 0},
		{"abc", 0},
		{"-10", 0},
		{"3", minTerminalRetention},
		{"2400", 40 * time.Minute},
		{"999999", maxTerminalRetention},
	}
	for _, tc := range cases {
		if got := parseTerminalRetentionQuery(tc.query); got != tc.want {
			t.Fatalf("parseTerminalRetentionQuery(%q) = %s, want %s", tc.query, got, tc.want)
		}
	}

	sDefault := &TerminalSession{}
	if sDefault.retentionDuration() != 30*time.Minute || sDefault.retentionSeconds() != 1800 {
		t.Fatalf("default retention = %s (%ds), want 30m (1800s)", sDefault.retentionDuration(), sDefault.retentionSeconds())
	}
	sCustom := &TerminalSession{Retention: 15 * time.Minute}
	if sCustom.retentionDuration() != 15*time.Minute || sCustom.retentionSeconds() != 900 {
		t.Fatalf("custom retention = %s (%ds), want 15m (900s)", sCustom.retentionDuration(), sCustom.retentionSeconds())
	}
}

func TestHeadlessBufferCursorsANSIStrippingAndWait(t *testing.T) {
	resetTerminalSessions(t)

	h := newHeadlessEndpoint("req-1", "client-1", "user-1", false, 20*time.Minute, 120, 36)
	t.Cleanup(h.Close)

	h.AppendOutput([]byte("\x1b]0;title\x07\x1b[32mhello\x1b[0m world\r\n"))
	res, err := h.waitAndRead(context.Background(), nil, nil, 0, 0, 0, true, true)
	if err != nil {
		t.Fatalf("waitAndRead failed: %v", err)
	}
	if res.Output != "hello world\n" {
		t.Fatalf("stripped output = %q, want %q", res.Output, "hello world\n")
	}
	if res.Cursor == 0 || res.DroppedBytes != 0 {
		t.Fatalf("unexpected cursor=%d dropped=%d", res.Cursor, res.DroppedBytes)
	}

	// Second incremental read picks up only new bytes from stored readCursor.
	go func() {
		time.Sleep(25 * time.Millisecond)
		h.AppendOutput([]byte("next line\r\n"))
	}()
	res2, err := h.waitAndRead(context.Background(), nil, nil, 0, 500*time.Millisecond, 20*time.Millisecond, true, true)
	if err != nil {
		t.Fatalf("waitAndRead incremental failed: %v", err)
	}
	if res2.Output != "next line\n" {
		t.Fatalf("incremental output = %q, want %q", res2.Output, "next line\n")
	}
	if res2.Cursor <= res.Cursor {
		t.Fatalf("cursor did not advance: %d <= %d", res2.Cursor, res.Cursor)
	}

	// Test ring buffer wraparound reports dropped bytes accurately.
	big := strings.Repeat("x", maxHeadlessBufferBytes+100)
	h.AppendOutput([]byte(big))
	res3, err := h.waitAndRead(context.Background(), &res2.Cursor, nil, maxHeadlessReadBytes, 0, 0, false, true)
	if err != nil {
		t.Fatalf("waitAndRead overflow failed: %v", err)
	}
	if res3.DroppedBytes <= 0 {
		t.Fatalf("expected positive DroppedBytes on overflow, got %d", res3.DroppedBytes)
	}
}

func TestHeadlessCtrlAndIsolationAndIdleExpiration(t *testing.T) {
	resetTerminalSessions(t)

	b, err := resolveCtrlSequence("ctrl+c")
	if err != nil || len(b) != 1 || b[0] != 0x03 {
		t.Fatalf("resolveCtrlSequence(ctrl+c) = %v, %v", b, err)
	}
	if _, err := resolveCtrlSequence("invalid-key"); err == nil {
		t.Fatal("expected error for invalid ctrl sequence")
	}

	h := newHeadlessEndpoint("req-idle", "client-a", "user-1", false, 80*time.Millisecond, 100, 30)
	t.Cleanup(h.Close)

	session := &TerminalSession{
		UUID:      "client-a",
		UserUUID:  "user-1",
		CreatedAt: time.Now(),
		Retention: 80 * time.Millisecond,
		Headless:  h,
	}
	TerminalSessionsMutex.Lock()
	TerminalSessions["req-idle"] = session
	TerminalSessionsMutex.Unlock()

	if allowed, _ := canAttachBrowserLocked(session, "client-a", "user-1", false, ""); allowed {
		t.Fatal("browser must not attach to headless terminal session")
	}
	if list := ListRecoverableSessions("user-1", false, ""); len(list) != 0 {
		t.Fatalf("headless session leaked into ListRecoverableSessions: %+v", list)
	}
	if hList := ListHeadless("user-1", false, ""); len(hList) != 1 || hList[0].RequestID != "req-idle" {
		t.Fatalf("ListHeadless unexpected: %+v", hList)
	}

	// Wait past keepalive timeout and confirm automatic cleanup runs.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		TerminalSessionsMutex.Lock()
		_, exists := TerminalSessions["req-idle"]
		TerminalSessionsMutex.Unlock()
		if !exists {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("headless session did not expire after idle keepalive timeout")
}

func TestInputHeadlessUsesCarriageReturnPreservesUnreadAndTrimsID(t *testing.T) {
	resetTerminalSessions(t)

	agentServerConn, agentClientConn := newControlPair(t)
	h := newHeadlessEndpoint("req-input", "client-a", "user-1", false, 20*time.Minute, 120, 36)
	t.Cleanup(h.Close)

	session := &TerminalSession{
		UUID:      "client-a",
		UserUUID:  "user-1",
		Agent:     agentServerConn,
		CreatedAt: time.Now(),
		Retention: 20 * time.Minute,
		Headless:  h,
	}
	TerminalSessionsMutex.Lock()
	TerminalSessions["req-input"] = session
	TerminalSessionsMutex.Unlock()

	// Unread welcome banner exists before InputHeadless is called.
	h.AppendOutput([]byte("banner\r\n"))

	receivedCh := make(chan []byte, 1)
	go func() {
		_ = agentClientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		msgType, data, err := agentClientConn.ReadMessage()
		if err != nil || msgType != websocket.BinaryMessage {
			return
		}
		receivedCh <- data
		time.Sleep(30 * time.Millisecond)
		h.AppendOutput([]byte("cmd-out\r\n"))
	}()

	waitMS := 500
	idleMS := 25
	keepaliveSec := 900
	res, err := InputHeadless(context.Background(), InputHeadlessOptions{
		RequestID:        "  req-input  ",
		UserUUID:         "user-1",
		Input:            "echo ok",
		AppendNewline:    true,
		WaitMS:           &waitMS,
		IdleMS:           &idleMS,
		KeepaliveSeconds: &keepaliveSec,
	})
	if err != nil {
		t.Fatalf("InputHeadless failed: %v", err)
	}

	select {
	case sent := <-receivedCh:
		if string(sent) != "echo ok\r" {
			t.Fatalf("agent received %q, want %q", string(sent), "echo ok\\r")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for agent input frame")
	}

	if res.Output != "banner\ncmd-out\n" {
		t.Fatalf("InputHeadless output = %q, want unread banner + new output", res.Output)
	}
	if res.KeepaliveSeconds != 900 {
		t.Fatalf("KeepaliveSeconds = %d, want 900", res.KeepaliveSeconds)
	}

	// ReadHeadless also accepts whitespace-padded request_id.
	keepalive2 := 1200
	readRes, err := ReadHeadless(context.Background(), ReadHeadlessOptions{
		RequestID:        " req-input ",
		UserUUID:         "user-1",
		KeepaliveSeconds: &keepalive2,
	})
	if err != nil {
		t.Fatalf("ReadHeadless failed: %v", err)
	}
	if readRes.KeepaliveSeconds != 1200 {
		t.Fatalf("ReadHeadless KeepaliveSeconds = %d, want 1200", readRes.KeepaliveSeconds)
	}
}
