package metric

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDialectRenderDeleteRollupsBatchSQL(t *testing.T) {
	where := "resolution_id = ? AND series_id IN (?, ?) AND bucket_milli < ?"

	sqliteSQL := sqliteDialect{}.renderDeleteRollupsBatchSQL("metric_rollups", where, 5000)
	if !strings.Contains(sqliteSQL, "WHERE rowid IN (SELECT rowid FROM metric_rollups WHERE "+where+" LIMIT 5000)") {
		t.Fatalf("unexpected sqlite batch delete SQL: %s", sqliteSQL)
	}

	mysqlSQL := mysqlDialect{}.renderDeleteRollupsBatchSQL("metric_rollups", where, 5000)
	if mysqlSQL != "DELETE FROM metric_rollups WHERE "+where+" LIMIT 5000" {
		t.Fatalf("unexpected mysql batch delete SQL: %s", mysqlSQL)
	}

	pgWhere := "resolution_id = $1 AND series_id IN ($2, $3) AND bucket_milli < $4"
	pgSQL := postgresDialect{}.renderDeleteRollupsBatchSQL("metric_rollups", pgWhere, 5000)
	if !strings.Contains(pgSQL, "WHERE ctid IN (SELECT ctid FROM metric_rollups WHERE "+pgWhere+" LIMIT 5000)") {
		t.Fatalf("unexpected postgres batch delete SQL: %s", pgSQL)
	}
}

func TestCleanupExpiredDeletesInBoundedBatchesAndPreservesFresh(t *testing.T) {
	ctx := context.Background()
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 2 * time.Hour},
			{Interval: 5 * time.Minute, Retention: 24 * time.Hour},
		},
	}
	s := newRollupStore(t, policy)
	s.cleanupBatchSize = 4

	if err := s.CreateMetric(ctx, Definition{
		Name:          "cpu.usage",
		Type:          TypeGauge,
		RetentionDays: 30,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	expiredStart := now.Add(-6 * time.Hour)
	freshStart := now.Add(-15 * time.Minute)

	points := make([]Point, 0, 30)
	for i := 0; i < 25; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage",
			EntityID:   "node-a",
			Timestamp:  expiredStart.Add(time.Duration(i) * time.Minute),
			Value:      float64(i),
		})
	}
	for i := 0; i < 5; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage",
			EntityID:   "node-a",
			Timestamp:  freshStart.Add(time.Duration(i) * time.Minute),
			Value:      float64(100 + i),
		})
	}
	writeRollupPointsAt(t, ctx, s, now, points...)
	if _, err := s.Flush(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.CleanupExpired(ctx, now)
	if err != nil {
		t.Fatalf("CleanupExpired failed: %v", err)
	}
	if deleted < 25 {
		t.Fatalf("expected at least 25 expired rows deleted across batches, got %d", deleted)
	}

	var remainingMinute int
	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM "+s.tables.rollups+" r JOIN "+s.tables.resolutions+" d ON d.id = r.resolution_id WHERE d.resolution_milli = ?",
		time.Minute.Milliseconds(),
	).Scan(&remainingMinute); err != nil {
		t.Fatal(err)
	}
	if remainingMinute != 5 {
		t.Fatalf("expected 5 fresh minute rollups preserved, got %d", remainingMinute)
	}
}

func TestCleanupExpiredDisabledMetricDeletesInBatches(t *testing.T) {
	ctx := context.Background()
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 24 * time.Hour},
		},
	}
	s := newRollupStore(t, policy)
	s.cleanupBatchSize = 3

	if err := s.CreateMetric(ctx, Definition{
		Name:          "net.in",
		Type:          TypeGauge,
		RetentionDays: 30,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	base := now.Add(-30 * time.Minute)
	points := make([]Point, 0, 10)
	for i := 0; i < 10; i++ {
		points = append(points, Point{
			MetricName: "net.in",
			EntityID:   "node-a",
			Timestamp:  base.Add(time.Duration(i) * time.Minute),
			Value:      float64(i + 1),
		})
	}
	writeRollupPointsAt(t, ctx, s, now, points...)
	if _, err := s.Flush(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	if _, err := s.UpdateMetricRetention(ctx, "net.in", 0); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.CleanupExpired(ctx, now)
	if err != nil {
		t.Fatalf("CleanupExpired(disabled) failed: %v", err)
	}
	if deleted < 10 {
		t.Fatalf("expected >= 10 rows deleted for disabled metric, got %d", deleted)
	}

	var remaining int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.rollups).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 rollups left for disabled metric, got %d", remaining)
	}
}

func TestDeleteBeforeDeletesInBoundedBatches(t *testing.T) {
	ctx := context.Background()
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 24 * time.Hour},
		},
	}
	s := newRollupStore(t, policy)
	s.cleanupBatchSize = 2

	if err := s.CreateMetric(ctx, Definition{
		Name:          "mem.used",
		Type:          TypeGauge,
		RetentionDays: 30,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	base := now.Add(-20 * time.Minute)
	points := make([]Point, 0, 9)
	for i := 0; i < 9; i++ {
		points = append(points, Point{
			MetricName: "mem.used",
			EntityID:   "node-a",
			Timestamp:  base.Add(time.Duration(i) * time.Minute),
			Value:      float64(i),
		})
	}
	writeRollupPointsAt(t, ctx, s, now, points...)
	if _, err := s.Flush(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	cutoff := base.Add(6 * time.Minute)
	deleted, err := s.DeleteBefore(ctx, "mem.used", cutoff)
	if err != nil {
		t.Fatalf("DeleteBefore failed: %v", err)
	}
	if deleted < 6 {
		t.Fatalf("expected >= 6 deleted, got %d", deleted)
	}

	var remaining int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.rollups).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 3 {
		t.Fatalf("expected 3 rollups remaining after DeleteBefore, got %d", remaining)
	}
}
