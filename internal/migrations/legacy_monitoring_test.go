package migrations

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
	appconfig "github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/metricstore"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestLegacyMonitoringTablesMigratedByOneShotMigration(t *testing.T) {
	ctx := context.Background()
	mainDB, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "komari.db"))+"?mode=rwc"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if sqlDB, err := mainDB.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	} else {
		t.Fatalf("legacy sql db: %v", err)
	}
	if err := mainDB.AutoMigrate(&models.Record{}, &models.GPURecord{}, &models.PingRecord{}); err != nil {
		t.Fatalf("migrate legacy tables: %v", err)
	}
	if err := mainDB.Table("records_long_term").AutoMigrate(&models.Record{}); err != nil {
		t.Fatalf("migrate legacy long-term table: %v", err)
	}

	base := time.Date(2026, 7, 8, 23, 42, 0, 0, time.UTC)
	if err := mainDB.Create(&models.Record{Client: "client-a", Time: base, Cpu: 12.5, Ram: 2048}).Error; err != nil {
		t.Fatalf("seed records: %v", err)
	}
	if err := mainDB.Table("records_long_term").Create(&models.Record{Client: "client-a", Time: base.Add(time.Minute), Cpu: 22.5, Ram: 4096}).Error; err != nil {
		t.Fatalf("seed records_long_term: %v", err)
	}
	if err := mainDB.Create(&models.GPURecord{Client: "client-a", Time: base, DeviceIndex: 0, DeviceName: "GPU 0", MemUsed: 1024, MemTotal: 2048, Utilization: 67, Temperature: 55}).Error; err != nil {
		t.Fatalf("seed gpu_records: %v", err)
	}
	if err := mainDB.Create(&models.PingRecord{Client: "client-a", TaskId: 7, Time: base, Value: 36}).Error; err != nil {
		t.Fatalf("seed ping_records: %v", err)
	}
	if err := mainDB.Create(&models.PingRecord{Client: "client-a", TaskId: 7, Time: base.Add(30 * time.Second), Value: -1}).Error; err != nil {
		t.Fatalf("seed loss ping_records: %v", err)
	}
	summary, err := InspectLegacyMonitoring(mainDB)
	if err != nil {
		t.Fatalf("inspect legacy monitoring summary: %v", err)
	}
	if summary.LoadRows != 2 || summary.GPURows != 1 || summary.LatencyRows != 2 || summary.MonitoringRows != 5 {
		t.Fatalf("unexpected legacy monitoring summary: %#v", summary)
	}
	if summary.EstimatedPoints != 21 || summary.RetentionDays < 1 {
		t.Fatalf("unexpected legacy point estimate or retention: %#v", summary)
	}

	metricDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "metrics.db"))+"?mode=rwc")
	if err != nil {
		t.Fatalf("open metric db: %v", err)
	}
	cfg := metricstore.DefaultStoreConfig(metricstore.DriverSQLite, "")
	cfg.DB = metricDB
	metricStore, err := metricstore.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	t.Cleanup(func() {
		_ = metricStore.Close()
		_ = metricDB.Close()
	})

	markDoneCalls := 0
	var lastProgress LegacyMonitoringProgress
	if _, err := MigrateLegacyMonitoring(ctx, mainDB, metricStore, func(progress LegacyMonitoringProgress) {
		lastProgress = progress
	}); err != nil {
		t.Fatalf("migrate legacy monitoring with progress: %v", err)
	}
	if lastProgress.SourceRowsDone != 5 || lastProgress.SourceRowsTotal != 5 || lastProgress.WrittenPoints != 21 {
		t.Fatalf("unexpected final migration progress: %#v", lastProgress)
	}

	stats, err := runLegacyMonitoringMigration(ctx, mainDB, metricStore, false, func() error {
		markDoneCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("run legacy monitoring migration: %v", err)
	}
	if markDoneCalls != 1 {
		t.Fatalf("expected migration marker to be written once, got %d", markDoneCalls)
	}
	if stats.Records != 2 || stats.GPU != 1 || stats.Ping != 2 {
		t.Fatalf("unexpected stats: %#v", stats)
	}

	hour := base.Truncate(time.Hour)
	cpuPoints := queryLegacyRollups(t, ctx, metricStore, metricstore.Query{MetricName: metricstore.MetricCPU, EntityID: "client-a", Start: hour.Add(-time.Second), End: hour.Add(time.Hour)})
	if len(cpuPoints) != 1 || math.Abs(cpuPoints[0].Value-22) > 1e-9 || !cpuPoints[0].Bucket.Equal(hour) {
		t.Fatalf("unexpected cpu points: %#v", cpuPoints)
	}

	gpuPoints := queryLegacyRollups(t, ctx, metricStore, metricstore.Query{MetricName: metricstore.MetricGPUDeviceUsage, EntityID: "client-a", Start: hour.Add(-time.Second), End: hour.Add(time.Hour), Tags: map[string]string{"device_index": "0"}})
	if len(gpuPoints) != 1 || gpuPoints[0].Value != 67 {
		t.Fatalf("unexpected gpu points: %#v", gpuPoints)
	}

	pingPoints := queryLegacyRollups(t, ctx, metricStore, metricstore.Query{MetricName: metricstore.MetricPingLatency, EntityID: "client-a", Start: hour.Add(-time.Second), End: hour.Add(time.Hour), Tags: map[string]string{"task_id": "7"}})
	if len(pingPoints) != 1 || math.Abs(pingPoints[0].Value-34.15) > 1e-9 || !pingPoints[0].Bucket.Equal(hour) {
		t.Fatalf("unexpected ping points: %#v", pingPoints)
	}

	pingLossPoints := queryLegacyRollups(t, ctx, metricStore, metricstore.Query{MetricName: metricstore.MetricPingLoss, EntityID: "client-a", Start: hour.Add(-time.Second), End: hour.Add(time.Hour), Tags: map[string]string{"task_id": "7"}})
	if len(pingLossPoints) != 1 || math.Abs(pingLossPoints[0].Value-0.95) > 1e-9 || !pingLossPoints[0].Bucket.Equal(hour) {
		t.Fatalf("unexpected ping loss points: %#v", pingLossPoints)
	}

	for _, table := range legacyMonitoringTables {
		if mainDB.Migrator().HasTable(table) {
			t.Fatalf("legacy table %s still exists", table)
		}
	}

	stats, err = runLegacyMonitoringMigration(ctx, mainDB, metricStore, true, func() error {
		markDoneCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("rerun completed legacy monitoring migration: %v", err)
	}
	if stats != (LegacyMonitoringStats{}) {
		t.Fatalf("completed migration should not scan legacy tables, got %#v", stats)
	}
	if markDoneCalls != 1 {
		t.Fatalf("completed migration rewrote marker, calls=%d", markDoneCalls)
	}
}

func TestLegacyHourlyP95PreservesHoursAndTaggedSeries(t *testing.T) {
	ctx := context.Background()
	metricDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "hourly-p95.db"))+"?mode=rwc")
	if err != nil {
		t.Fatalf("open metric db: %v", err)
	}
	cfg := metricstore.DefaultStoreConfig(metricstore.DriverSQLite, "")
	cfg.DB = metricDB
	store, err := metricstore.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_ = metricDB.Close()
	})
	if err := store.UpsertMetric(ctx, metricstore.Definition{Name: "test.p95", Type: metricstore.TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatalf("create test metric: %v", err)
	}

	base := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
	aggregator := &legacyHourlyP95Aggregator{store: store}
	inputs := [][]metricstore.Point{
		{{MetricName: "test.p95", EntityID: "node-a", Timestamp: base.Add(time.Minute), Value: 10, Tags: map[string]string{"task_id": "1"}}},
		{{MetricName: "test.p95", EntityID: "node-a", Timestamp: base.Add(2 * time.Minute), Value: 20, Tags: map[string]string{"task_id": "1"}}},
		{{MetricName: "test.p95", EntityID: "node-a", Timestamp: base.Add(time.Hour), Value: 30, Tags: map[string]string{"task_id": "1"}}},
		{{MetricName: "test.p95", EntityID: "node-a", Timestamp: base.Add(time.Minute), Value: 100, Tags: map[string]string{"task_id": "2"}}},
	}
	for _, points := range inputs {
		if _, err := aggregator.Add(ctx, points); err != nil {
			t.Fatalf("add aggregate input: %v", err)
		}
	}
	if _, err := aggregator.Flush(ctx); err != nil {
		t.Fatalf("flush aggregate input: %v", err)
	}

	taskOne := queryLegacyRollups(t, ctx, store, metricstore.Query{
		MetricName: "test.p95", EntityID: "node-a", Start: base.Add(-time.Second), End: base.Add(2 * time.Hour),
		Tags: map[string]string{"task_id": "1"}, Order: metricstore.OrderAsc,
	})
	if len(taskOne) != 2 || math.Abs(taskOne[0].Value-19.5) > 1e-9 || taskOne[1].Value != 30 {
		t.Fatalf("unexpected task one aggregates: %#v", taskOne)
	}
	taskTwo := queryLegacyRollups(t, ctx, store, metricstore.Query{
		MetricName: "test.p95", EntityID: "node-a", Start: base.Add(-time.Second), End: base.Add(2 * time.Hour),
		Tags: map[string]string{"task_id": "2"}, Order: metricstore.OrderAsc,
	})
	if len(taskTwo) != 1 || taskTwo[0].Value != 100 || !taskTwo[0].Bucket.Equal(base) {
		t.Fatalf("unexpected task two aggregates: %#v", taskTwo)
	}
}

func queryLegacyRollups(t *testing.T, ctx context.Context, store *metricstore.Store, query metricstore.Query) []metricstore.AggregatePoint {
	t.Helper()
	points, err := store.Series(ctx, query, metricstore.AggLast, time.Hour, true, query.End)
	if err != nil {
		t.Fatalf("query %s rollups: %v", query.MetricName, err)
	}
	return points
}

func TestLegacyRecordProjectionFillsMissingMetricColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "minimal-legacy.db"))+"?mode=rwc"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open minimal legacy db: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	} else {
		t.Fatalf("minimal legacy sql db: %v", err)
	}
	if err := db.Exec("CREATE TABLE records_minimal (client TEXT NOT NULL, time DATETIME NOT NULL, cpu REAL NOT NULL)").Error; err != nil {
		t.Fatalf("create minimal legacy table: %v", err)
	}
	base := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
	if err := db.Exec("INSERT INTO records_minimal (client, time, cpu) VALUES (?, ?, ?)", "node-a", base, 42.5).Error; err != nil {
		t.Fatalf("insert minimal legacy row: %v", err)
	}
	projection, err := legacyRecordProjection(db, "records_minimal")
	if err != nil {
		t.Fatalf("build legacy projection: %v", err)
	}
	var record models.Record
	if err := db.Raw(projection).Scan(&record).Error; err != nil {
		t.Fatalf("scan projected legacy row: %v", err)
	}
	if record.Client != "node-a" || !record.Time.Equal(base) || record.Cpu != 42.5 {
		t.Fatalf("unexpected projected record: %#v", record)
	}
	if record.ConnectionsUdp != 0 || record.NetTotalDown != 0 {
		t.Fatalf("missing metric columns were not zero-filled: %#v", record)
	}
}

func TestCompleteLegacyMonitoringMigrationFinalizesBeforeMarkingDone(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "finalize.db"))+"?mode=rwc"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open finalization database: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	} else {
		t.Fatalf("finalization sql db: %v", err)
	}
	appconfig.SetDb(db)
	if err := db.AutoMigrate(&models.Record{}); err != nil {
		t.Fatalf("migrate legacy table: %v", err)
	}
	if err := appconfig.Set(legacyMonitoringMigrationDoneKey, false); err != nil {
		t.Fatalf("reset completion marker: %v", err)
	}

	finalized := false
	if err := CompleteLegacyMonitoringMigration(db, func() error {
		finalized = true
		if db.Migrator().HasTable(&models.Record{}) {
			t.Fatal("legacy table still exists during finalization")
		}
		done, err := appconfig.GetAs[bool](legacyMonitoringMigrationDoneKey, false)
		if err != nil {
			return err
		}
		if done {
			t.Fatal("completion marker was written before finalization")
		}
		return nil
	}); err != nil {
		t.Fatalf("complete legacy migration: %v", err)
	}
	if !finalized {
		t.Fatal("finalizer was not called")
	}
	done, err := appconfig.GetAs[bool](legacyMonitoringMigrationDoneKey, false)
	if err != nil {
		t.Fatalf("read completion marker: %v", err)
	}
	if !done {
		t.Fatal("completion marker was not written after finalization")
	}

	if err := db.AutoMigrate(&models.Record{}); err != nil {
		t.Fatalf("restore legacy table: %v", err)
	}
	if err := appconfig.Set(legacyMonitoringMigrationDoneKey, false); err != nil {
		t.Fatalf("reset completion marker after success: %v", err)
	}
	finalizeErr := errors.New("vacuum failed")
	if err := CompleteLegacyMonitoringMigration(db, func() error { return finalizeErr }); !errors.Is(err, finalizeErr) {
		t.Fatalf("finalization error = %v, want %v", err, finalizeErr)
	}
	done, err = appconfig.GetAs[bool](legacyMonitoringMigrationDoneKey, false)
	if err != nil {
		t.Fatalf("read completion marker after failure: %v", err)
	}
	if done {
		t.Fatal("failed finalization wrote the completion marker")
	}
}
