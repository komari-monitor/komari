package trafficledger

// The same UTC instant falls in different billing months on either side of Tokyo midnight.
import (
	"context"
	"testing"
	"time"
)

func TestTimezoneChangeAcrossMonthPreservesCounters(t *testing.T) {
	m, _ := newTestManager(t)
	at := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	cfg := CycleConfig{Mode: ModeMonthly, ResetDay: 1, IntervalDays: 30}
	if err := m.UpdateConfig(context.Background(), "node-1", UpdateConfigRequest{CycleConfig: cfg}, reportPtr("node-1", at, 100, 200, 500)); err != nil {
		t.Fatal(err)
	}
	e := m.entries["node-1"]
	e.row.AccumulatedUp = 44
	e.row.OffsetUp = 9
	for _, zone := range []string{"UTC", "Asia/Tokyo", "UTC"} {
		if err := m.setDefaultTimezoneAt(zone, at); err != nil {
			t.Fatal(err)
		}
		if e.row.AccumulatedUp != 44 || e.row.OffsetUp != 9 || len(m.closures) != 0 {
			t.Fatalf("%s changed accounting", zone)
		}
	}
}
