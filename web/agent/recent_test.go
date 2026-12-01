package agent

// Recent report window: steady-state cost and RecordReport/GetRecentReports semantics.
//   TestRecentWindowSteadyStateNoAlloc  L15
//   TestRecentWindowOrderAndOwnership   L35
//   BenchmarkRecentWindowSteadyState    L59

import (
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestRecentWindowSteadyStateNoAlloc(t *testing.T) {
	start := time.Now().UTC()
	var w recentWindow
	for i := range 90 {
		w.insert(v2.Report{UpdatedAt: start.Add(time.Duration(i) * time.Second)})
	}
	step := 90
	if got := testing.AllocsPerRun(1000, func() {
		step++
		at := start.Add(time.Duration(step) * time.Second)
		w.trimBefore(at.Add(-recentReportRetention))
		w.insert(v2.Report{UpdatedAt: at})
	}); got != 0 {
		t.Fatalf("steady-state trim+insert allocated %v times, want 0", got)
	}
	if w.len != 61 {
		t.Fatalf("window holds %d reports, want 61", w.len)
	}
}

func TestRecentWindowOrderAndOwnership(t *testing.T) {
	defer DeleteLatestReport("window")
	now := time.Now().UTC()
	for _, at := range []time.Time{now, now.Add(-time.Second), now.Add(time.Second)} {
		RecordReport(v2.Report{UUID: "window", UpdatedAt: at})
	}
	got := GetRecentReports("window")
	if len(got) != 3 || !got[0].UpdatedAt.Before(got[1].UpdatedAt) || !got[1].UpdatedAt.Before(got[2].UpdatedAt) {
		t.Fatalf("recent reports = %v, want 3 ascending by time", got)
	}
	got[0].UUID = "mutated"
	if again := GetRecentReports("window"); again[0].UUID != "window" {
		t.Fatal("GetRecentReports exposed internal storage")
	}
	RecordReport(v2.Report{UUID: "window", UpdatedAt: now.Add(-2 * time.Minute)})
	if got := GetRecentReports("window"); len(got) != 3 {
		t.Fatalf("expired report entered the window: %d reports", len(got))
	}
	DeleteLatestReport("window")
	if got := GetRecentReports("window"); got == nil || len(got) != 0 {
		t.Fatalf("deleted window returned %v, want non-nil empty slice", got)
	}
}

func BenchmarkRecentWindowSteadyState(b *testing.B) {
	start := time.Now().UTC()
	var w recentWindow
	for i := range 90 {
		w.insert(v2.Report{UpdatedAt: start.Add(time.Duration(i) * time.Second)})
	}
	step := 90
	b.ReportAllocs()
	for b.Loop() {
		step++
		at := start.Add(time.Duration(step) * time.Second)
		w.trimBefore(at.Add(-recentReportRetention))
		w.insert(v2.Report{UpdatedAt: at})
	}
	if w.len != 61 {
		b.Fatalf("window holds %d reports, want 61", w.len)
	}
}
