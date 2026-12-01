package tasks

// Sort guards for SamplePingRecordsByTask: the downsample path must stay free of
// reflection-based sorts.
// Function index: L18 sampleFixture / L33 TestPingSummarySortsAvoidReflectSort / L43 TestSamplePingRecordsByTaskSortAllocs / L60 BenchmarkSamplePingRecordsByTask

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

var benchSampleSink []models.PingRecord

func sampleFixture(tasks, per int) []models.PingRecord {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	recs := make([]models.PingRecord, 0, tasks*per)
	for id := 1; id <= tasks; id++ {
		for i := range per {
			recs = append(recs, models.PingRecord{TaskId: uint(id), Time: start.Add(time.Duration(i) * time.Second), Value: i % 50})
		}
	}
	for i := range recs {
		j := (i*7919 + 13) % len(recs)
		recs[i], recs[j] = recs[j], recs[i]
	}
	return recs
}

func TestPingSummarySortsAvoidReflectSort(t *testing.T) {
	src, err := os.ReadFile("ping_summary.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(src, []byte("sort.")) {
		t.Fatal("ping_summary.go still uses reflection-based sort calls; use slices.Sort* instead")
	}
}

func TestSamplePingRecordsByTaskSortAllocs(t *testing.T) {
	recs := sampleFixture(4, 500)
	out := SamplePingRecordsByTask(recs, 800)
	if len(out) != 800 {
		t.Fatalf("got %d sampled records, want 800", len(out))
	}
	for i := 1; i < len(out); i++ {
		if out[i].Time.Before(out[i-1].Time) {
			t.Fatalf("sampled records not ascending at %d", i)
		}
	}
	allocs := testing.AllocsPerRun(50, func() { benchSampleSink = SamplePingRecordsByTask(recs, 800) })
	if allocs > 58 {
		t.Fatalf("SamplePingRecordsByTask allocates %.0f times, want <= 58", allocs)
	}
}

func BenchmarkSamplePingRecordsByTask(b *testing.B) {
	recs := sampleFixture(4, 500)
	b.ReportAllocs()
	for b.Loop() {
		benchSampleSink = SamplePingRecordsByTask(recs, 800)
	}
}
