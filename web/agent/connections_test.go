package agent

// Online UUID listing: de-duplication across the WebSocket and presence
// tables, expiry handling and the allocation budget of GetAllOnlineUUIDs.
//   - seedOnline: swaps the connection tables for one test or benchmark.
//   - TestGetAllOnlineUUIDsDedup: overlap and expired presence.
//   - TestGetAllOnlineUUIDsAllocs / BenchmarkGetAllOnlineUUIDs: one slice per call.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/komari-monitor/komari/web/connection"
)

type presence = struct {
	id     int64
	expire time.Time
}

// seedOnline replaces the connection tables and restores them afterwards.
func seedOnline(t testing.TB, connected, present, expired []string) {
	t.Helper()
	mu.Lock()
	oldConnected, oldPresence := connectedClients, presenceOnly
	connectedClients = make(map[string]*connection.SafeConn, len(connected))
	presenceOnly = make(map[string]presence, len(present)+len(expired))
	for _, uuid := range connected {
		connectedClients[uuid] = &connection.SafeConn{}
	}
	for _, uuid := range present {
		presenceOnly[uuid] = presence{expire: time.Now().Add(time.Minute)}
	}
	for _, uuid := range expired {
		presenceOnly[uuid] = presence{expire: time.Now().Add(-time.Second)}
	}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		connectedClients, presenceOnly = oldConnected, oldPresence
		mu.Unlock()
	})
}

func onlineFixture(n int) (connected, present []string) {
	for i := 0; i < n; i++ {
		connected = append(connected, fmt.Sprintf("ws-%d", i))
		present = append(present, fmt.Sprintf("post-%d", i))
	}
	return connected, present
}

func TestGetAllOnlineUUIDsDedup(t *testing.T) {
	seedOnline(t, []string{"ws", "both"}, []string{"both", "post"}, []string{"gone"})
	got := GetAllOnlineUUIDs()
	slices.Sort(got)
	if want := []string{"both", "post", "ws"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestGetAllOnlineUUIDsAllocs(t *testing.T) {
	connected, present := onlineFixture(64)
	seedOnline(t, connected, present, nil)
	if got := testing.AllocsPerRun(100, func() { _ = GetAllOnlineUUIDs() }); got != 1 {
		t.Fatalf("allocations per call: %v, want 1", got)
	}
}

func BenchmarkGetAllOnlineUUIDs(b *testing.B) {
	connected, present := onlineFixture(100)
	seedOnline(b, connected, present, nil)
	b.ReportAllocs()
	for b.Loop() {
		_ = GetAllOnlineUUIDs()
	}
}
