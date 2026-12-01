package tasks

// Guards sortPingRecordsByTime: stable order and one allocation.
// Function index: L17 TestSortPingRecordsByTimeMatchesStableSort / L38 TestSortPingRecordsByTimeAllocs / L46 BenchmarkSortPingRecordsByTime.

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func TestSortPingRecordsByTimeMatchesStableSort(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := [][]int{{}, {0}, {3, 1, 2, 0}, {2, 2, 1, 1, 0}, {5, 0, 5, 3, 3, 1}}
	for _, offsets := range cases {
		var got, want []models.PingRecord
		for i, off := range offsets {
			rec := models.PingRecord{TaskId: 1, Value: i, Time: base.Add(time.Duration(off) * time.Second)}
			got = append(got, rec)
			want = append(want, rec)
		}
		sort.SliceStable(want, func(i, j int) bool { return want[i].Time.Before(want[j].Time) })
		sortPingRecordsByTime(got)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("offsets %v: got %v, want %v", offsets, got, want)
		}
	}
}

func TestSortPingRecordsByTimeAllocs(t *testing.T) {
	recs := sampleFixture(1, 500)
	allocs := testing.AllocsPerRun(100, func() { sortPingRecordsByTime(recs) })
	if allocs > 1 {
		t.Fatalf("sortPingRecordsByTime allocates %.0f times, want <= 1", allocs)
	}
}

func BenchmarkSortPingRecordsByTime(b *testing.B) {
	src := sampleFixture(1, 500)
	recs := make([]models.PingRecord, len(src))
	b.ReportAllocs()
	for b.Loop() {
		copy(recs, src)
		sortPingRecordsByTime(recs)
	}
}
