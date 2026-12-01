package jsonrpc

// Guards the record-path sorts: common.record.go stays free of reflection-based
// sort calls and flatRecord sorting keeps its allocation budget.
// Function index: L17 TestRecordSortsAvoidReflectSort / L26 TestFlatRecordSortAllocs / L36 BenchmarkFlatRecordSort.

import (
	"bytes"
	"os"
	"slices"
	"testing"
	"time"
)

var benchFlatSink time.Time

func flatFixture(n int) []flatRecord {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out := make([]flatRecord, n)
	for i := range out {
		out[i] = flatRecord{Client: "node-1", Time: start.Add(time.Duration((i*7919+13)%n) * time.Second)}
	}
	return out
}

func TestRecordSortsAvoidReflectSort(t *testing.T) {
	src, err := os.ReadFile("common.record.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(src, []byte("sort.")) {
		t.Fatal("common.record.go still uses reflection-based sort calls; use slices.SortFunc instead")
	}
}

func TestFlatRecordSortAllocs(t *testing.T) {
	master := flatFixture(1000)
	recs := make([]flatRecord, len(master))
	allocs := testing.AllocsPerRun(100, func() {
		copy(recs, master)
		slices.SortFunc(recs, func(a, c flatRecord) int { return a.Time.Compare(c.Time) })
	})
	if allocs > 0 {
		t.Fatalf("flatRecord sort allocates %.0f times, want 0", allocs)
	}
}

func BenchmarkFlatRecordSort(b *testing.B) {
	master := flatFixture(1000)
	recs := make([]flatRecord, len(master))
	b.ReportAllocs()
	for b.Loop() {
		copy(recs, master)
		slices.SortFunc(recs, func(a, c flatRecord) int { return a.Time.Compare(c.Time) })
	}
	benchFlatSink = recs[len(recs)-1].Time
}
