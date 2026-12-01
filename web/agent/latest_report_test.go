package agent

// L19 seedLatestReports
// L40 TestGetLatestReportAllocs
// L61 TestGetLatestReportFor
// L79 TestGetLatestReportForAllocs

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

// seedLatestReports swaps the latest-report store for n synthetic entries
// and restores the original map when the test ends.
func seedLatestReports(t testing.TB, n int) {
	t.Helper()
	saved := latestReport
	seeded := make(map[string]v2.Report, n)
	now := time.Now().UTC()
	for i := range n {
		uuid := fmt.Sprintf("rep-%d", i)
		seeded[uuid] = v2.Report{UUID: uuid, UpdatedAt: now, CPU: v2.CPUReport{Usage: float64(i)}}
	}
	mu.Lock()
	latestReport = seeded
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		latestReport = saved
		mu.Unlock()
	})
}

// TestGetLatestReportAllocs guards against the result map being grown
// entry by entry: it must not cost more than a pre-sized copy.
func TestGetLatestReportAllocs(t *testing.T) {
	const n = 200
	seedLatestReports(t, n)
	mu.RLock()
	src := latestReport
	mu.RUnlock()
	reference := testing.AllocsPerRun(50, func() {
		m := make(map[string]*v2.Report, len(src))
		for k, v := range src {
			item := v
			m[k] = &item
		}
	})
	got := testing.AllocsPerRun(50, func() { _ = GetLatestReport() })
	if got > reference+2 {
		t.Fatalf("GetLatestReport allocates %.1f per call, pre-sized copy needs %.1f", got, reference)
	}
}

// TestGetLatestReportFor pins the single-uuid contract: a detached copy
// equal to the map form, and nil for unknown agents.
func TestGetLatestReportFor(t *testing.T) {
	seedLatestReports(t, 3)
	got := GetLatestReportFor("rep-1")
	if got == nil {
		t.Fatal("GetLatestReportFor dropped a known uuid")
	}
	if want := GetLatestReport()["rep-1"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("GetLatestReportFor = %+v, want %+v", got, want)
	}
	got.CPU.Usage = -1
	if again := GetLatestReportFor("rep-1"); again.CPU.Usage == -1 {
		t.Fatal("returned report aliases the stored one")
	}
	if GetLatestReportFor("missing") != nil {
		t.Fatal("unknown uuid must return nil")
	}
}

func TestGetLatestReportForAllocs(t *testing.T) {
	seedLatestReports(t, 200)
	if got := testing.AllocsPerRun(100, func() { _ = GetLatestReportFor("rep-7") }); got > 1 {
		t.Fatalf("GetLatestReportFor allocates %.1f per call, want <= 1", got)
	}
}
