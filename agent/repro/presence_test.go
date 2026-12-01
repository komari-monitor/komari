//go:build komari_audit

package repro

// TestAuditExpiredPresence 對照兩個在線狀態 API。BenchmarkOnlineLookup 量測單點查詢的配置量。
import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/komari-monitor/komari/web/agent"
	"github.com/komari-monitor/komari/web/connection"
)

func TestAuditExpiredPresence(t *testing.T) {
	const uuid = "audit-http-node"
	agent.MarkV2Client(uuid)
	t.Cleanup(func() { agent.DeleteConnectedClients(uuid) })
	agent.KeepAlivePresence(uuid, 1, time.Minute)
	agent.SetPresence(uuid, 1, false)
	listed := slices.Contains(agent.GetAllOnlineUUIDs(), uuid)
	if listed || agent.IsAgentOnline(uuid) {
		t.Fatalf("after HTTP presence expiry: online list=%v, IsAgentOnline=%v", listed, agent.IsAgentOnline(uuid))
	}
}

func BenchmarkOnlineLookup(b *testing.B) {
	for _, count := range []int{1, 100, 1000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			for i := 0; i < count; i++ {
				id := strconv.Itoa(i)
				agent.SetConnectedClients(id, &connection.SafeConn{})
				b.Cleanup(func() { agent.DeleteConnectedClients(id) })
			}
			b.ReportAllocs()
			for b.Loop() {
				agent.IsAgentOnline("0")
			}
		})
	}
}
