package tasks

// Function index: L13 TestPingWork L33 BenchmarkPingWork

// TestPingWork checks tied timestamps and verifies that sampling preserves input ownership.
import (
	"github.com/komari-monitor/komari/database/models"
	"slices"
	"testing"
	"time"
)

func TestPingWork(t *testing.T) {
	at := time.Unix(1, 0)
	p := []models.PingRecord{{TaskId: 2, Time: at, Value: 2}, {TaskId: 1, Time: at, Value: 1}, {TaskId: 2, Time: at, Value: 3}, {TaskId: 1, Time: at, Value: 4}, {TaskId: 1, Time: at, Value: 5}, {TaskId: 2, Time: at, Value: 6}}
	out := SamplePingRecordsByTask(p, 4)
	var values []int
	for _, r := range out {
		values = append(values, r.Value)
	}
	if !slices.Equal(values, []int{1, 5, 2, 6}) {
		t.Fatal(values)
	}
	out[0].Value = 0
	if p[1].Value != 1 {
		t.Fatal("input alias")
	}
	s := SummarizePingRecords(p)
	if s.Tasks[1].Latest != 1 || s.Tasks[2].Latest != 2 || s.Tasks[1].P50 != 4 {
		t.Fatal(s)
	}
}
func BenchmarkPingWork(b *testing.B) {
	p := sampleFixture(4, 500)
	b.Run("R59Summary", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			s := SummarizePingRecords(p)
			if len(s.Tasks) != 4 {
				b.Fatal(s)
			}
		}
	})
	b.Run("R60Sample", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchSampleSink = SamplePingRecordsByTask(p, 800)
		}
	})
}
