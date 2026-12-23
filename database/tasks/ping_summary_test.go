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
