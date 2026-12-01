//go:build komari_audit

package repro

// 以下兩個測試分別驗證零延遲的下限，以及相同輸入重查時的抽樣結果。
import (
	"testing"

	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/database/tasks"
)

func TestAuditZeroPing(t *testing.T) {
	s := tasks.SummarizePingRecords([]models.PingRecord{{Client: "a", TaskId: 1, Value: 0}, {Client: "a", TaskId: 1, Value: 5}})
	if c, task := s.Clients["a"].Min, s.Tasks[1].Min; c != 0 || task != 0 {
		t.Fatalf("client min=%d, task min=%d; want 0 for both", c, task)
	}
}

func TestAuditRepeatableSample(t *testing.T) {
	points := []models.PingRecord{{TaskId: 1}, {TaskId: 2}, {TaskId: 3}}
	first := tasks.SamplePingRecordsByTask(points, 1)[0].TaskId
	for i := 0; i < 256; i++ {
		if id := tasks.SamplePingRecordsByTask(points, 1)[0].TaskId; id != first {
			t.Fatalf("identical input picked task %d and task %d", first, id)
		}
	}
}
