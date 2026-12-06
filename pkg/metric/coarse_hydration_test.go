package metric

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestHydrateUnsealedCoarseRollupsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "metrics.db")
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 600 * time.Minute},
			{Interval: 5 * time.Minute, Retention: 3000 * time.Minute},
			{Interval: time.Hour, Retention: 600 * time.Hour},
		},
	}

	s1, err := Open(ctx, SQLite(dbPath, WithRollupPolicy(policy)))
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	if err := s1.CreateMetric(ctx, Definition{
		Name:          "traffic.down",
		Type:          TypeGauge,
		RetentionDays: 90,
	}); err != nil {
		t.Fatalf("create metric: %v", err)
	}

	// Simulate an hour HH:00..HH:59 with a restart/rebuild reload at HH:27:20,
	// including a split minute at HH:27 (one sample before restart, one after).
	hourStart := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	expectedTotalSum := 0.0
	expectedTotalCount := int64(0)
	expectedFiveMin := make(map[int64]float64)

	record := func(s *Store, ts time.Time, val float64) {
		writeRollupPointsAt(t, ctx, s, ts, Point{
			MetricName: "traffic.down",
			EntityID:   "node-a",
			Timestamp:  ts,
			Value:      val,
		})
		expectedTotalSum += val
		expectedTotalCount++
		b5 := bucketStartMillis(ts.UnixMilli(), (5 * time.Minute).Milliseconds())
		expectedFiveMin[b5] += val
	}

	// Write HH:00 .. HH:26 (1 sample per minute) + first half of HH:27.
	for m := 0; m < 27; m++ {
		ts := hourStart.Add(time.Duration(m)*time.Minute + 10*time.Second)
		record(s1, ts, float64(100+m))
	}
	record(s1, hourStart.Add(27*time.Minute+10*time.Second), 500)

	// At HH:27:20, HH:00-05, HH:05-10, HH:10-15 have sealed (grace = 10m), while
	// HH:15-20, HH:20-25, HH:25-30 (5m) and HH:00-59 (1h) are still unsealed.
	restartAt := hourStart.Add(27*time.Minute + 20*time.Second)
	if _, err := s1.Flush(ctx, restartAt); err != nil {
		t.Fatalf("s1 flush: %v", err)
	}
	if _, err := s1.FlushCoarse(ctx, restartAt); err != nil {
		t.Fatalf("s1 flush coarse: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// Reopen a fresh Store (simulating process restart or non-in-place reload)
	// and hydrate unsealed coarse windows as of restartAt + 5s.
	policy2 := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 600 * time.Minute},
			{Interval: 5 * time.Minute, Retention: 3000 * time.Minute},
			{Interval: time.Hour, Retention: 720 * time.Hour},
		},
	}
	s2, err := Open(ctx, SQLite(dbPath, WithRollupPolicy(policy2)))
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	restored, err := s2.hydrateUnsealedCoarseRollups(ctx, restartAt.Add(5*time.Second))
	if err != nil {
		t.Fatalf("hydrate s2: %v", err)
	}
	if restored == 0 {
		t.Fatalf("expected unsealed coarse children to be hydrated, got 0")
	}

	// Write second half of HH:27 (same minute split across restart!) and HH:28..HH:59.
	record(s2, hourStart.Add(27*time.Minute+40*time.Second), 700)
	for m := 28; m < 60; m++ {
		ts := hourStart.Add(time.Duration(m)*time.Minute + 10*time.Second)
		record(s2, ts, float64(100+m))
	}

	// Flush the final minute (HH:59) right after the hour ends (HH+1:01), then
	// advance past all grace windows and seal the coarse rollups.
	if _, err := s2.Flush(ctx, hourStart.Add(time.Hour+time.Minute)); err != nil {
		t.Fatalf("s2 flush final minute: %v", err)
	}
	sealAt := hourStart.Add(time.Hour + 20*time.Minute)
	if _, err := s2.FlushCoarse(ctx, sealAt); err != nil {
		t.Fatalf("s2 flush coarse: %v", err)
	}

	// Verify all 12 five-minute buckets exist with exact sums (zero gaps, zero double counts).
	rows5m, err := queryPersistedRollupRows(t, ctx, s2, "traffic.down", 5*time.Minute, hourStart, hourStart.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows5m) != 12 {
		t.Fatalf("expected 12 five-minute buckets, got %d", len(rows5m))
	}
	for b5, wantSum := range expectedFiveMin {
		got, ok := rows5m[b5]
		if !ok {
			t.Fatalf("missing 5m bucket at %s", fromMillis(b5))
		}
		if math.Abs(got.sum-wantSum) > 1e-6 {
			t.Fatalf("5m bucket %s sum = %v, want %v", fromMillis(b5), got.sum, wantSum)
		}
	}

	// Verify the hour bucket has the exact total sum and sample count across the entire hour.
	rows1h, err := queryPersistedRollupRows(t, ctx, s2, "traffic.down", time.Hour, hourStart, hourStart.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got1h, ok := rows1h[hourStart.UnixMilli()]
	if !ok {
		t.Fatalf("missing 1h bucket at %s", hourStart)
	}
	if got1h.count != expectedTotalCount {
		t.Fatalf("1h bucket count = %d, want %d", got1h.count, expectedTotalCount)
	}
	if math.Abs(got1h.sum-expectedTotalSum) > 1e-6 {
		t.Fatalf("1h bucket sum = %v, want %v", got1h.sum, expectedTotalSum)
	}
}

func TestUpdateRollupPolicyInPlacePreservesUnsealedCoarseRollups(t *testing.T) {
	ctx := context.Background()
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 600 * time.Minute},
			{Interval: 5 * time.Minute, Retention: 3000 * time.Minute},
			{Interval: time.Hour, Retention: 600 * time.Hour},
		},
	}
	s := newRollupStore(t, policy)
	if err := s.CreateMetric(ctx, Definition{
		Name:          "traffic.up",
		Type:          TypeGauge,
		RetentionDays: 90,
	}); err != nil {
		t.Fatal(err)
	}

	hourStart := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	expectedSum := 0.0
	for m := 15; m < 27; m++ {
		ts := hourStart.Add(time.Duration(m)*time.Minute + 15*time.Second)
		val := float64(m * 10)
		writeRollupPointsAt(t, ctx, s, ts, Point{
			MetricName: "traffic.up",
			EntityID:   "node-b",
			Timestamp:  ts,
			Value:      val,
		})
		expectedSum += val
	}
	if _, err := s.Flush(ctx, hourStart.Add(27*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Hot-reload retention hours from 600h -> 720h in place at HH:27.
	updated := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 600 * time.Minute},
			{Interval: 5 * time.Minute, Retention: 3000 * time.Minute},
			{Interval: time.Hour, Retention: 720 * time.Hour},
		},
	}
	if err := s.UpdateRollupPolicy(updated); err != nil {
		t.Fatalf("UpdateRollupPolicy failed: %v", err)
	}
	if got := s.rollupPolicy().Tiers[2].Retention; got != 720*time.Hour {
		t.Fatalf("updated hour retention = %v, want 720h", got)
	}

	for m := 27; m < 30; m++ {
		ts := hourStart.Add(time.Duration(m)*time.Minute + 15*time.Second)
		val := float64(m * 10)
		writeRollupPointsAt(t, ctx, s, ts, Point{
			MetricName: "traffic.up",
			EntityID:   "node-b",
			Timestamp:  ts,
			Value:      val,
		})
		expectedSum += val
	}

	if _, err := s.Flush(ctx, hourStart.Add(31*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sealAt := hourStart.Add(time.Hour + 20*time.Minute)
	if _, err := s.FlushCoarse(ctx, sealAt); err != nil {
		t.Fatal(err)
	}

	rows5m, err := queryPersistedRollupRows(t, ctx, s, "traffic.up", 5*time.Minute, hourStart.Add(15*time.Minute), hourStart.Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows5m) != 3 {
		t.Fatalf("expected 3 five-minute buckets in HH:15..HH:30, got %d", len(rows5m))
	}
	sum5m := 0.0
	for _, r := range rows5m {
		sum5m += r.sum
	}
	if math.Abs(sum5m-expectedSum) > 1e-6 {
		t.Fatalf("sum of 5m buckets = %v, want %v", sum5m, expectedSum)
	}
}

type persistedRollupSummary struct {
	count int64
	sum   float64
}

func queryPersistedRollupRows(t *testing.T, ctx context.Context, s *Store, metricName string, interval time.Duration, start, end time.Time) (map[int64]persistedRollupSummary, error) {
	t.Helper()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT r.bucket_milli, r.count, r.sum
		 FROM `+s.tables.rollups+` r
		 JOIN `+s.tables.series+` s ON s.id = r.series_id
		 JOIN `+s.tables.resolutions+` d ON d.id = r.resolution_id
		 WHERE s.metric_name = ? AND d.resolution_milli = ? AND r.bucket_milli >= ? AND r.bucket_milli < ?`,
		metricName, interval.Milliseconds(), start.UnixMilli(), end.UnixMilli(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]persistedRollupSummary)
	for rows.Next() {
		var bucket int64
		var summary persistedRollupSummary
		if err := rows.Scan(&bucket, &summary.count, &summary.sum); err != nil {
			return nil, err
		}
		out[bucket] = summary
	}
	return out, rows.Err()
}
