//go:build komari_audit

package repro

// 此測試確認跨過一個平年後，閏日排程仍能找到下一次執行時間。
import (
	"testing"
	"time"

	"github.com/komari-monitor/komari/internal/scheduler"
)

func TestAuditLeapDay(t *testing.T) {
	s, err := scheduler.Parse("0 0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2025, 3, 1, 0, 0, 0, 0, time.Local)
	want := time.Date(2028, 2, 29, 0, 0, 0, 0, time.Local)
	if got := s.Next(from); !got.Equal(want) {
		t.Fatalf("next=%v; want %v", got, want)
	}
}
