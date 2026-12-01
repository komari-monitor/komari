package jsonrpc

// L16 BenchmarkLatestReportPtr

import (
	"fmt"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
)

// BenchmarkLatestReportPtr covers the single-uuid lookup used by the
// traffic admin RPC while many agents are reporting.
func BenchmarkLatestReportPtr(b *testing.B) {
	for i := range 200 {
		uuid := fmt.Sprintf("bench-rep-%d", i)
		agent_runtime.RecordReport(v2.Report{UUID: uuid, UpdatedAt: time.Now().UTC()})
		b.Cleanup(func() { agent_runtime.DeleteLatestReport(uuid) })
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = latestReportPtr("bench-rep-7")
	}
}
