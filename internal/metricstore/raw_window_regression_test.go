package metricstore

import (
	"context"
	"testing"
	"time"
)

func TestOldestRawMinuteRebuildKeepsHiddenPrefix(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "periodic trim"
		if late {
			name = "late arrival"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.CreateMetric(ctx, Definition{Name: "oldest-minute", Type: TypeGauge, RetentionDays: 1}); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 7, 27, 12, 10, 30, 0, time.UTC)
			base := now.Add(-DefaultRollupRawRetention).Truncate(time.Minute)
			point := func(sec int, v float64) Point {
				return Point{MetricName: "oldest-minute", EntityID: "n1", Timestamp: base.Add(time.Duration(sec) * time.Second), Value: v}
			}
			write := func(at time.Time, points ...Point) {
				t.Helper()
				prepared, err := preparePoints(points)
				if err != nil {
					t.Fatal(err)
				}
				rebuild := s.writeRawPoints(prepared, at)
				if err := s.writePreparedHotRollups(ctx, prepared, at, rebuild); err != nil {
					t.Fatal(err)
				}
			}
			first := now
			if !late {
				first = now.Add(-time.Minute)
			}
			write(first, point(5, 1), point(40, 2))
			s.trimRawWindow(now)
			// Only the second sample is still in the visible window. Correcting
			// it must preserve the first sample in the persisted minute.
			write(now, point(40, 4))
			var count int
			var sum float64
			if err := s.db.QueryRowContext(ctx, "SELECT count, sum FROM "+s.tables.rollups+" WHERE bucket_milli = ?", base.UnixMilli()).Scan(&count, &sum); err != nil {
				t.Fatal(err)
			}
			if count != 2 || sum != 5 {
				t.Fatalf("got count=%d sum=%g, want count=2 sum=5", count, sum)
			}
		})
	}
}
