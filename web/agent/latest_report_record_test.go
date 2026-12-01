package agent

// L15 TestRecordReportAllocs
// L27 BenchmarkRecordReport

import (
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

// TestRecordReportAllocs: a steady-state report (agent already known) must not
// allocate; the latest-report map stores values, not per-report pointers.
func TestRecordReportAllocs(t *testing.T) {
	const uuid = "record-alloc"
	t.Cleanup(func() { DeleteLatestReport(uuid) })
	// A timestamp older than the retention window skips the recent-report
	// window, isolating the latest-report store.
	stale := time.Now().UTC().Add(-2 * recentReportRetention)
	RecordReport(v2.Report{UUID: uuid, UpdatedAt: stale})
	if got := testing.AllocsPerRun(200, func() { RecordReport(v2.Report{UUID: uuid, UpdatedAt: stale}) }); got != 0 {
		t.Fatalf("RecordReport allocates %.1f per steady-state report, want 0", got)
	}
}

func BenchmarkRecordReport(b *testing.B) {
	const uuid = "record-bench"
	b.Cleanup(func() { DeleteLatestReport(uuid) })
	stale := time.Now().UTC().Add(-2 * recentReportRetention)
	RecordReport(v2.Report{UUID: uuid, UpdatedAt: stale})
	b.ReportAllocs()
	for b.Loop() {
		RecordReport(v2.Report{UUID: uuid, UpdatedAt: stale})
	}
}
