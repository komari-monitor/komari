package metricstore

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCoarseRollupSealingAndUnsealedTailFoldAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "coarse.db")
	open := func() *Store {
		cfg := DefaultStoreConfig(DriverSQLite, dsn)
		cfg.RollupPolicy = RollupPolicy{
			RawRetention: DefaultRollupRawRetention,
			Tiers: []RollupTier{
				{Interval: time.Minute, Retention: 10 * time.Hour},
				{Interval: 5 * time.Minute, Retention: 48 * time.Hour},
				{Interval: time.Hour, Retention: 7 * 24 * time.Hour},
			},
			Compression: 30,
		}
		s, err := Open(ctx, cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		return s
	}

	s := open()
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	base := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	// Write 8 minutes of samples: 10:00..10:04 (first 5m bucket) and 10:05..10:07 (second 5m bucket).
	var pts []Point
	for m := 0; m < 8; m++ {
		pts = append(pts, Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base.Add(time.Duration(m)*time.Minute + 10*time.Second), Value: float64((m + 1) * 10)})
	}
	if err := s.WriteBatch(ctx, pts); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	// Close and reopen before sealing: verifies no hydration needed & unsealed tail-fold works.
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	s = open()
	defer s.Close()

	// Seal at 10:15:00 -> 10:00 (5m) seals (10:00+5m+10m=10:15), 10:05 (5m) stays unsealed.
	written, err := s.FlushCoarse(ctx, base.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("FlushCoarse: %v", err)
	}
	if written != 1 {
		t.Fatalf("FlushCoarse wrote %d rows, want 1", written)
	}

	// Query 5m across [10:00, 10:08]: should return BOTH sealed 10:00 (avg=30, count=5)
	// AND unsealed 10:05 folded from persisted 1m rows (avg=70, count=3).
	got, err := s.Series(ctx, Query{MetricName: "cpu.usage", EntityID: "n1", Start: base, End: base.Add(8 * time.Minute)}, AggAvg, 5*time.Minute, true, base.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("Series 5m: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d buckets, want 2: %#v", len(got), got)
	}
	if got[0].Value != 30 || got[0].Count != 5 {
		t.Fatalf("bucket 0 = %#v, want avg=30 count=5", got[0])
	}
	if got[1].Value != 70 || got[1].Count != 3 {
		t.Fatalf("bucket 1 = %#v, want avg=70 count=3", got[1])
	}

	// Late sample into already-sealed 10:00 (5m) must NOT overwrite the sealed 5m row.
	if err := s.Write(ctx, Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base.Add(2*time.Minute + 30*time.Second), Value: 999}); err != nil {
		t.Fatalf("late write: %v", err)
	}
	if _, err := s.Flush(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("flush late write: %v", err)
	}
	if _, err := s.FlushCoarse(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("FlushCoarse second: %v", err)
	}
	got2, err := s.Series(ctx, Query{MetricName: "cpu.usage", EntityID: "n1", Start: base, End: base.Add(8 * time.Minute)}, AggAvg, 5*time.Minute, true, base.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("Series 5m after late write: %v", err)
	}
	if len(got2) != 2 || got2[0].Value != 30 || got2[0].Count != 5 {
		t.Fatalf("sealed bucket mutated after late write: %#v", got2)
	}
}

func TestTDigestCodecPercentilesAndLegacyReencode(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "digest.db")
	s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, dsn))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "lat", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}

	base := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Minute)
	var pts []Point
	for i := 1; i <= 100; i++ {
		pts = append(pts, Point{MetricName: "lat", EntityID: "n1", Timestamp: base.Add(time.Duration(i*500) * time.Millisecond), Value: float64(i)})
	}
	if err := s.WriteBatch(ctx, pts); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	if _, err := s.Compact(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("compact: %v", err)
	}

	res, err := s.SeriesBatch(ctx, BatchSeriesQuery{
		Specs: []BatchSeriesSpec{{
			MetricName:   "lat",
			Aggregations: []Aggregation{AggP50, AggP95, AggP99, AggStdDev, AggMin, AggMax},
			Interval:     time.Minute, PreserveSeries: true,
		}},
		EntityIDs: []string{"n1"}, Start: base, End: base.Add(2 * time.Minute),
	}, base.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("SeriesBatch: %v", err)
	}
	p50 := res.Values["lat"][AggP50][0].Value
	p99 := res.Values["lat"][AggP99][0].Value
	if math.Abs(p50-50.5) > 2 || math.Abs(p99-99.5) > 2 {
		t.Fatalf("percentiles out of bounds: p50=%v p99=%v", p50, p99)
	}

	// Simulate legacy raw 'TD' blob and verify ReclaimSpace re-encodes it cleanly.
	td := NewTDigest(30)
	for i := 1; i <= 100; i++ {
		td.Add(float64(i), 1)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE metric_rollups SET digest = ?", td.Encode()); err != nil {
		t.Fatalf("inject legacy TD blob: %v", err)
	}
	if err := s.ReclaimSpace(ctx); err != nil {
		t.Fatalf("ReclaimSpace: %v", err)
	}
	var blob []byte
	if err := s.db.QueryRowContext(ctx, "SELECT digest FROM metric_rollups LIMIT 1").Scan(&blob); err != nil {
		t.Fatalf("read reencoded digest: %v", err)
	}
	if len(blob) < 3 || blob[0] != 'T' || (blob[1] != 'Z' && blob[1] != 'U') {
		t.Fatalf("expected TZ/TU envelope after ReclaimSpace, got %q", blob[:min(len(blob), 3)])
	}
	decoded, err := DecodeTDigest(blob)
	if err != nil || math.Abs(decoded.Quantile(0.5)-50.5) > 2 {
		t.Fatalf("reencoded digest unreadable: err=%v q50=%v", err, decoded)
	}
}

func TestExactUpsertOverwriteRebuildsHotRollup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "m", Type: TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	ts := now.Add(10 * time.Second)
	if err := s.Write(ctx, Point{MetricName: "m", EntityID: "e1", Timestamp: ts, Value: 10}); err != nil {
		t.Fatalf("write 1: %v", err)
	}
	if err := s.Write(ctx, Point{MetricName: "m", EntityID: "e1", Timestamp: ts, Value: 50}); err != nil {
		t.Fatalf("write overwrite: %v", err)
	}
	pts, err := s.Query(ctx, Query{MetricName: "m", EntityID: "e1", Start: now, End: now.Add(time.Minute)})
	if err != nil || len(pts) != 1 || pts[0].Value != 50 {
		t.Fatalf("raw points = %#v (err=%v), want single overwritten value 50", pts, err)
	}
	agg, err := s.Series(ctx, Query{MetricName: "m", EntityID: "e1", Start: now, End: now.Add(time.Minute)}, AggAvg, time.Minute, true, now.Add(time.Minute))
	if err != nil || len(agg) != 1 || agg[0].Value != 50 || agg[0].Count != 1 {
		t.Fatalf("rebuilt hot rollup = %#v (err=%v), want avg=50 count=1", agg, err)
	}
}

func TestExportImportAndLegacyRestructure(t *testing.T) {
	ctx := context.Background()
	// 1. Export -> Import across stores.
	src, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer src.Close()
	dst, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer dst.Close()

	def := Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}
	_ = src.CreateMetric(ctx, def)
	base := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Hour)
	_ = src.WriteBatch(ctx, []Point{
		{MetricName: "cpu.usage", EntityID: "e1", Timestamp: base, Value: 10},
		{MetricName: "cpu.usage", EntityID: "e1", Timestamp: base.Add(20 * time.Second), Value: 30},
	})
	_, _ = src.Compact(ctx, base.Add(30*time.Minute))

	migrated, err := migrateBetweenStores(ctx, src, dst, nil)
	if err != nil || migrated == 0 {
		t.Fatalf("migrateBetweenStores = %d, %v", migrated, err)
	}
	got, err := dst.Series(ctx, Query{MetricName: "cpu.usage", EntityID: "e1", Start: base.Add(-time.Minute), End: base.Add(10 * time.Minute)}, AggAvg, time.Minute, true, base.Add(30*time.Minute))
	if err != nil || len(got) != 1 || got[0].Value != 20 || got[0].Count != 2 {
		t.Fatalf("migrated series = %#v, err=%v", got, err)
	}

	// 2. Legacy 1.x schema detection + Restructure + DiscardHistory.
	legacyDSN := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite3", legacyDSN)
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	nowNano := time.Now().UTC().Add(-2 * time.Hour).UnixNano()
	for _, stmt := range []string{
		`CREATE TABLE metric_definitions (name TEXT PRIMARY KEY, type TEXT NOT NULL, unit TEXT NOT NULL, description TEXT NOT NULL, retention_days INTEGER NOT NULL, metadata TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`,
		`CREATE TABLE metric_points (id INTEGER PRIMARY KEY AUTOINCREMENT, metric_name TEXT NOT NULL, entity_id TEXT NOT NULL, tags_hash TEXT NOT NULL, ts_nano INTEGER NOT NULL, value REAL NOT NULL, tags TEXT NOT NULL, labels TEXT NOT NULL, created_at INTEGER NOT NULL)`,
		`INSERT INTO metric_definitions VALUES ('cpu.usage','gauge','%','CPU',7,'{}',1000,1000)`,
	} {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("seed legacy stmt: %v", err)
		}
	}
	if _, err := rawDB.Exec(`INSERT INTO metric_points (metric_name, entity_id, tags_hash, ts_nano, value, tags, labels, created_at) VALUES ('cpu.usage','e1',?,?,42.5,'{}','{}',?)`, emptyTagsHash, nowNano, nowNano); err != nil {
		t.Fatalf("insert legacy point: %v", err)
	}
	_ = rawDB.Close()

	cfg := DefaultStoreConfig(DriverSQLite, legacyDSN)
	cfg.AutoMigrate = false
	ls, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	defer ls.Close()
	if need, err := ls.NeedsRestructure(ctx); err != nil || !need {
		t.Fatalf("NeedsRestructure = %v, %v; want true", need, err)
	}
	res, err := ls.Restructure(ctx, nil)
	if err != nil || res.RowsCopied != 1 || res.Metrics != 1 {
		t.Fatalf("Restructure = %#v, %v", res, err)
	}
	if need, err := ls.NeedsRestructure(ctx); err != nil || need {
		t.Fatalf("NeedsRestructure after upgrade = %v, %v; want false", need, err)
	}
	if _, err := ls.DiscardHistory(ctx, nil); err != nil {
		t.Fatalf("DiscardHistory: %v", err)
	}
	if defs, err := ls.ListMetrics(ctx); err != nil || len(defs) != 1 {
		t.Fatalf("DiscardHistory lost definitions: %#v, %v", defs, err)
	}
}

func TestDialectSQLRendering(t *testing.T) {
	tbl := newTables("metric_")
	plan := seriesDictPlan{MetricNames: []string{"cpu.usage"}, EntityIDs: []string{"n1"}, Tags: map[string]string{"a.b": "1"}}
	qPG, _ := DriverPostgreSQL.renderSeriesDictionary(tbl, "idx", plan)
	if !strings.Contains(qPG, "ANY($1::text[])") || !strings.Contains(qPG, "s.tags->>'a.b' = $3") {
		t.Fatalf("unexpected postgres SQL: %s", qPG)
	}
	qMy, _ := DriverMySQL.renderSeriesDictionary(tbl, "idx", plan)
	if !strings.Contains(qMy, "FORCE INDEX (idx)") || !strings.Contains(qMy, "JSON_UNQUOTE(JSON_EXTRACT") {
		t.Fatalf("unexpected mysql SQL: %s", qMy)
	}
	qSq, _ := DriverSQLite.renderSeriesDictionary(tbl, "idx", plan)
	if !strings.Contains(qSq, "INDEXED BY idx") || !strings.Contains(qSq, "json_extract(") {
		t.Fatalf("unexpected sqlite SQL: %s", qSq)
	}
	if got := DriverMySQL.blobType(); got != "LONGBLOB" {
		t.Fatalf("DriverMySQL.blobType() = %q, want LONGBLOB", got)
	}
}

func TestSeriesBatchConstantRollupsPercentileNoDoubleCount(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultStoreConfig(DriverSQLite, filepath.Join(t.TempDir(), "p50.db"))
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	base := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	var pts []Point
	for i := 0; i < 10; i++ {
		pts = append(pts,
			Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base.Add(time.Duration(i) * time.Second), Value: 100},
			Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base.Add(time.Minute + time.Duration(i)*time.Second), Value: 200},
		)
	}
	if err := s.WriteBatch(ctx, pts); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := s.FlushAllHot(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	res, err := s.SeriesBatch(ctx, BatchSeriesQuery{
		Specs: []BatchSeriesSpec{{MetricName: "cpu.usage", Aggregations: []Aggregation{AggP50, AggAvg, AggCount}, Interval: 5 * time.Minute}},
		Start: base, End: base.Add(5 * time.Minute),
	}, base.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("SeriesBatch: %v", err)
	}
	p50Pts := res.Values["cpu.usage"][AggP50]
	if len(p50Pts) != 1 || p50Pts[0].Count != 20 || math.Abs(p50Pts[0].Value-150) > 1e-6 {
		t.Fatalf("constant bucket merge p50 = %+v, want Value=150 Count=20", p50Pts)
	}
}

func TestSeriesBatchTailFallbackPreservesUnsealedSeries(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultStoreConfig(DriverSQLite, filepath.Join(t.TempDir(), "tail.db"))
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	base := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	// Seal 10:00 5m bucket for n1 only.
	if err := s.Write(ctx, Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base.Add(10 * time.Second), Value: 10}); err != nil {
		t.Fatalf("write n1: %v", err)
	}
	if _, err := s.Flush(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("flush n1: %v", err)
	}
	if _, err := s.FlushCoarse(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("flush coarse n1: %v", err)
	}
	// Late persisted 1m bucket for n2 inside the same 10:00 5m bucket (no 5m row for n2 yet).
	if err := s.Write(ctx, Point{MetricName: "cpu.usage", EntityID: "n2", Timestamp: base.Add(20 * time.Second), Value: 20}); err != nil {
		t.Fatalf("write n2: %v", err)
	}
	if _, err := s.Flush(ctx, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("flush n2: %v", err)
	}
	// Hot-only brand-new series n3 inside the same 10:00 5m bucket.
	now := time.Now().UTC().Truncate(time.Minute)
	if err := s.Write(ctx, Point{MetricName: "cpu.usage", EntityID: "n3", Timestamp: now.Add(5 * time.Second), Value: 30}); err != nil {
		t.Fatalf("write n3: %v", err)
	}

	res, err := s.SeriesBatch(ctx, BatchSeriesQuery{
		Specs: []BatchSeriesSpec{{MetricName: "cpu.usage", Aggregations: []Aggregation{AggAvg}, Interval: 5 * time.Minute, GroupByEntity: true}},
		Start: base, End: now.Add(time.Minute),
	}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("SeriesBatch: %v", err)
	}
	got := map[string]float64{}
	for _, pt := range res.Values["cpu.usage"][AggAvg] {
		got[pt.EntityID] = pt.Value
	}
	if got["n1"] != 10 || got["n2"] != 20 || got["n3"] != 30 {
		t.Fatalf("per-series tail fallback values = %v, want n1=10 n2=20 n3=30", got)
	}
}

func TestSeriesMergesRollupAndRawAcrossRetentionCutoff(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultStoreConfig(DriverSQLite, filepath.Join(t.TempDir(), "cutoff.db"))
	cfg.RollupPolicy = RollupPolicy{
		RawRetention: 30 * time.Minute,
		Tiers:        []RollupTier{{Interval: time.Minute, Retention: 24 * time.Hour}},
	}
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "cutoff", Type: TypeGauge, RetentionDays: 30}); err != nil {
		t.Fatalf("create metric: %v", err)
	}

	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := s.WriteBatch(ctx, []Point{
		{MetricName: "cutoff", EntityID: "n1", Timestamp: now.Add(-55 * time.Minute), Value: 10},
		{MetricName: "cutoff", EntityID: "n1", Timestamp: now.Add(-25 * time.Minute), Value: 100},
	}); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	if _, err := s.Compact(ctx, now); err != nil {
		t.Fatalf("compact: %v", err)
	}

	got, err := s.Series(ctx, Query{
		MetricName: "cutoff",
		EntityID:   "n1",
		Start:      now.Add(-time.Hour),
		End:        now,
	}, AggAvg, time.Hour, true, now)
	if err != nil {
		t.Fatalf("series: %v", err)
	}
	if len(got) != 1 || got[0].Count != 2 || math.Abs(got[0].Value-55) > 1e-9 {
		t.Fatalf("expected rollup and raw halves merged, got %#v", got)
	}
}

func TestRestructureMissingForeignKeysDoesNotDeadlockSingleConnPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Single-connection pool (ReadPoolSize == 0, MaxOpenConns == 1).
	cfg := DefaultStoreConfig(DriverSQLite, filepath.Join(t.TempDir(), "nofk.db"))
	cfg.AutoMigrate = false
	cfg.ReadPoolSize = 0
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	// Create normalized tables WITHOUT foreign key constraints to trigger rebuildNormalizedSchema.
	stmts := []string{
		`CREATE TABLE metric_definitions (name VARCHAR(191) PRIMARY KEY, type VARCHAR(32) NOT NULL, unit VARCHAR(64) NOT NULL DEFAULT '', description TEXT NOT NULL, retention_days INTEGER NOT NULL DEFAULT 0, metadata TEXT NOT NULL, created_at_milli BIGINT NOT NULL, updated_at_milli BIGINT NOT NULL)`,
		`CREATE TABLE metric_label_sets (id INTEGER PRIMARY KEY AUTOINCREMENT, labels_hash VARCHAR(64) NOT NULL, labels TEXT NOT NULL, UNIQUE(labels_hash))`,
		`CREATE TABLE metric_series (id INTEGER PRIMARY KEY AUTOINCREMENT, metric_name VARCHAR(191) NOT NULL, entity_id VARCHAR(191) NOT NULL, tags_hash VARCHAR(64) NOT NULL, tags TEXT NOT NULL, UNIQUE(metric_name, entity_id, tags_hash))`,
		`CREATE TABLE metric_resolutions (id INTEGER PRIMARY KEY AUTOINCREMENT, resolution_milli BIGINT NOT NULL, UNIQUE(resolution_milli))`,
		`CREATE TABLE metric_rollups (series_id BIGINT NOT NULL, resolution_id BIGINT NOT NULL, label_id BIGINT NOT NULL, bucket_milli BIGINT NOT NULL, count BIGINT NOT NULL, sum DOUBLE PRECISION NOT NULL, sum_sq DOUBLE PRECISION NOT NULL, min_val DOUBLE PRECISION NOT NULL, max_val DOUBLE PRECISION NOT NULL, first_val DOUBLE PRECISION NOT NULL, first_ts_milli BIGINT NOT NULL, last_val DOUBLE PRECISION NOT NULL, last_ts_milli BIGINT NOT NULL, digest BLOB, created_at_milli BIGINT NOT NULL, UNIQUE(series_id, resolution_id, label_id, bucket_milli))`,
		`CREATE TABLE metric_store_state (state_key VARCHAR(64) PRIMARY KEY, phase VARCHAR(32) NOT NULL, upper_rowid BIGINT NOT NULL, cursor_rowid BIGINT NOT NULL, updated_at_milli BIGINT NOT NULL)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	base := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	if err := s.Write(ctx, Point{MetricName: "cpu.usage", EntityID: "n1", Timestamp: base, Value: 42}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := s.FlushAllHot(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if need, err := s.NeedsRestructure(ctx); err != nil || !need {
		t.Fatalf("NeedsRestructure = %v, %v; want true", need, err)
	}
	res, err := s.Restructure(ctx, nil)
	if err != nil {
		t.Fatalf("Restructure failed: %v", err)
	}
	if res.RowsCopied != 1 || res.Metrics != 1 {
		t.Fatalf("Restructure = %+v, want RowsCopied=1 Metrics=1", res)
	}
	if need, err := s.NeedsRestructure(ctx); err != nil || need {
		t.Fatalf("NeedsRestructure after rebuild = %v, %v; want false", need, err)
	}
}

func TestRateSeriesIdentityAndRawCutoffRegressions(t *testing.T) {
	// H3: computeRate ignores negative counter jitter rather than injecting a spike.
	rate := computeRate([]rollupRateSample{
		{timestamp: 1000, value: 1000},
		{timestamp: 2000, value: 990},
		{timestamp: 3000, value: 1010},
	})
	if math.Abs(rate-10.0) > 1e-9 {
		t.Fatalf("computeRate = %v, want 10.0", rate)
	}

	// H2: NewSeriesIdentity preserves JSON lexical order and nil vs empty tags.
	id10 := NewSeriesIdentity("n1", map[string]string{"task_id": "10"}).Key()
	id2 := NewSeriesIdentity("n1", map[string]string{"task_id": "2"}).Key()
	if !(id10 < id2) {
		t.Fatalf("expected lexical JSON order %q < %q", id10, id2)
	}
	if NewSeriesIdentity("n1", nil).Key() == NewSeriesIdentity("n1", map[string]string{}).Key() {
		t.Fatal("expected nil and empty tags to have distinct SeriesIdentity keys")
	}

	// H4 & M4: raw query enforces visibleCutoff, omits tags from SeriesIdentity when OmitTags=true,
	// and QueryMetrics returns IsRaw=false when entity scope is empty.
	ctx := context.Background()
	s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, filepath.Join(t.TempDir(), "raw.db")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.WriteBatch(ctx, []Point{
		{MetricName: "cpu.usage", EntityID: "n1", Timestamp: now.Add(-time.Minute), Value: 1, Tags: map[string]string{"k": "b"}},
		{MetricName: "cpu.usage", EntityID: "n1", Timestamp: now.Add(-time.Minute), Value: 2, Tags: map[string]string{"k": "a"}},
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Inject an un-trimmed expired raw sample directly to verify visibleCutoff filters it out.
	s.rawMu.Lock()
	for _, ser := range s.raw {
		ser.samples = append([]rawSample{{ts: now.Add(-20 * time.Minute).UnixMilli(), val: 999}}, ser.samples...)
	}
	s.rawMu.Unlock()

	got, err := s.QueryBatch(ctx, BatchQuery{
		MetricNames:           []string{"cpu.usage"},
		Start:                 now.Add(-30 * time.Minute),
		End:                   now,
		OmitTags:              true,
		IncludeSeriesIdentity: true,
	})
	if err != nil {
		t.Fatalf("QueryBatch: %v", err)
	}
	pts := got["cpu.usage"]
	if len(pts) != 2 {
		t.Fatalf("expected 2 visible raw points (expired sample hidden), got %d: %+v", len(pts), pts)
	}
	wantNilIdentity := NewSeriesIdentity("n1", nil).Key()
	for _, pt := range pts {
		if pt.SeriesIdentity.Key() != wantNilIdentity {
			t.Fatalf("OmitTags SeriesIdentity = %q, want %q", pt.SeriesIdentity.Key(), wantNilIdentity)
		}
	}

	emptyRes, err := QueryMetrics(ctx, MetricsQuery{
		Store: s, Mode: QueryPoints, Source: SourceRaw,
		Specs: []MetricSpec{{Name: "cpu.usage"}}, Start: now.Add(-5 * time.Minute), End: now, Now: now,
	})
	if err != nil {
		t.Fatalf("QueryMetrics empty entities: %v", err)
	}
	if emptyRes.IsRaw {
		t.Fatal("expected IsRaw=false when entity scope is empty")
	}
}
