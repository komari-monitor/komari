package tasks

import (
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func TestSummarizePingRecordsKeepsZeroLatencyAsMin(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recs := []models.PingRecord{
		{Client: "c1", TaskId: 1, Value: 0, Time: base},
		{Client: "c1", TaskId: 1, Value: 5, Time: base.Add(time.Minute)},
		{Client: "c1", TaskId: 1, Value: 3, Time: base.Add(2 * time.Minute)},
	}

	got := SummarizePingRecords(recs)

	if min := got.Clients["c1"].Min; min != 0 {
		t.Fatalf("client Min = %d, want 0", min)
	}
	if min := got.Tasks[1].Min; min != 0 {
		t.Fatalf("task Min = %d, want 0", min)
	}
	if max := got.Tasks[1].Max; max != 5 {
		t.Fatalf("task Max = %d, want 5", max)
	}
}

func TestSummarizePingRecordsVolatility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []int
		valid  int
		want   float64
	}{
		{"zero median with spike", []int{0, 0, 0, 0, 100}, 5, 10},
		{"all zero", []int{0, 0, 0}, 3, 0},
		{"all lost", []int{-1, -1}, 0, 0},
		{"positive median", []int{20, 20, 20, 20, 100}, 5, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records []models.PingRecord
			for _, value := range tc.values {
				records = append(records, models.PingRecord{Client: "c1", TaskId: 1, Value: value})
			}
			got := SummarizePingRecords(records).Tasks[1]
			if got.Valid != tc.valid || got.P99P50Ratio != tc.want {
				t.Fatalf("want %d valid probes and volatility %g, got %+v", tc.valid, tc.want, got)
			}
		})
	}
}
