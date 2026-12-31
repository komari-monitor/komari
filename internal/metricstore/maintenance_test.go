package metricstore

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestInspectAndReclaimStorage(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	installTestStore(t, s)

	info, err := InspectStorage(ctx)
	if err != nil {
		t.Fatalf("inspect storage: %v", err)
	}
	if info.Driver != DriverSQLite || info.Action != MaintenanceVacuum {
		t.Fatalf("unexpected storage info: %#v", info)
	}
	if info.Size != 0 {
		t.Fatalf("in-memory storage size = %d, want 0", info.Size)
	}

	result, err := ReclaimSpace(ctx)
	if err != nil {
		t.Fatalf("reclaim space: %v", err)
	}
	if result.Driver != DriverSQLite || result.Action != MaintenanceVacuum {
		t.Fatalf("unexpected maintenance result: %#v", result)
	}
	if result.BeforeSizeError != nil || result.AfterSizeError != nil {
		t.Fatalf("unexpected size errors: before=%v after=%v", result.BeforeSizeError, result.AfterSizeError)
	}
}

func TestReclaimSpaceWaitsForStore(t *testing.T) {
	s, err := Open(context.Background(), DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	installTestStore(t, s)

	if err := storeOperations.Acquire(context.Background(), 1); err != nil {
		t.Fatalf("acquire shared store operation gate: %v", err)
	}
	done := make(chan struct{})
	var result MaintenanceResult
	var reclaimErr error
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	go func() {
		result, reclaimErr = ReclaimSpace(canceledCtx)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("reclaim returned while another operation held the gate")
	case <-time.After(25 * time.Millisecond):
	}
	storeOperations.Release(1)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reclaim did not resume after the gate was released")
	}
	if reclaimErr != nil {
		t.Fatalf("reclaim error: %v", reclaimErr)
	}
	if result.Driver != DriverSQLite || result.Action != MaintenanceVacuum {
		t.Fatalf("reclaim result lost store metadata: %#v", result)
	}
	if result.BeforeSizeError != nil || result.AfterSizeError != nil {
		t.Fatalf("unexpected size errors: before=%v after=%v", result.BeforeSizeError, result.AfterSizeError)
	}
	compactCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := Compact(compactCtx, time.Now()); err != nil {
		t.Fatalf("compact should not wait for report writes: %v", err)
	}
	if !compactOperations.TryAcquire(storeOperationGateWeight) {
		t.Fatal("acquire compact operation gate")
	}
	defer releaseExclusive(compactOperations)
	if _, err := Compact(context.Background(), time.Now()); !errors.Is(err, ErrCompactInProgress) {
		t.Fatalf("overlapping compact error = %v, want %v", err, ErrCompactInProgress)
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelCleanup()
	if _, err := CleanupExpired(cleanupCtx, time.Now()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retention cleanup behind compaction error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestRetentionCleanupWaitsForCompaction(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	installTestStore(t, s)
	if err := s.CreateMetric(ctx, Definition{Name: "retention.wait", Type: TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	if err := s.WriteBatch(ctx, []Point{{MetricName: "retention.wait", EntityID: "node", Timestamp: old, Value: 1}}); err != nil {
		t.Fatalf("write expired point: %v", err)
	}
	if _, err := s.Flush(ctx, now); err != nil {
		t.Fatalf("flush expired point: %v", err)
	}
	rollupRows := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.rollups).Scan(&n); err != nil {
			t.Fatalf("count rollup rows: %v", err)
		}
		return n
	}
	if n := rollupRows(); n == 0 {
		t.Fatal("expired rollup rows missing before cleanup")
	}

	// One unit stays free so that TryAcquire(1) fails only once the cleanup is queued behind the gate.
	held := storeOperationGateWeight - 1
	if !compactOperations.TryAcquire(held) {
		t.Fatal("acquire compact operation gate")
	}
	release := sync.OnceFunc(func() { compactOperations.Release(held) })
	defer release()

	type cleanupResult struct {
		deleted int64
		err     error
	}
	done := make(chan cleanupResult, 1)
	go func() {
		deleted, err := CleanupExpired(ctx, now)
		done <- cleanupResult{deleted, err}
	}()
	timeout := time.After(5 * time.Second)
	for compactOperations.TryAcquire(1) {
		compactOperations.Release(1)
		select {
		case got := <-done:
			t.Fatalf("retention cleanup returned while compaction held the gate: deleted = %d, err = %v", got.deleted, got.err)
		case <-timeout:
			t.Fatal("retention cleanup never waited for the compact gate")
		default:
			runtime.Gosched()
		}
	}

	release()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("retention cleanup after compaction: %v", got.err)
		}
		if got.deleted == 0 {
			t.Fatal("retention cleanup deleted no rows after compaction finished")
		}
	case <-timeout:
		t.Fatal("retention cleanup did not resume after compaction released the gate")
	}
	if n := rollupRows(); n != 0 {
		t.Fatalf("expired rollup rows after cleanup = %d, want 0", n)
	}
}

func TestInspectStorageRequiresInitializedStore(t *testing.T) {
	storeMu.Lock()
	previous := store
	store = nil
	storeMu.Unlock()
	t.Cleanup(func() {
		storeMu.Lock()
		store = previous
		storeMu.Unlock()
	})

	if _, err := InspectStorage(context.Background()); !errors.Is(err, ErrStoreNotInitialized) {
		t.Fatalf("inspect error = %v, want %v", err, ErrStoreNotInitialized)
	}
}

func TestCloseStoreContextCancelsMigrationBeforeTakingStoreLock(t *testing.T) {
	s, err := Open(context.Background(), DefaultStoreConfig(DriverSQLite, ":memory:"))
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	installTestStore(t, s)

	migrationCtx, cancelMigration := context.WithCancel(context.Background())
	done := make(chan struct{})
	if !storeOperations.TryAcquire(storeOperationGateWeight) {
		t.Fatal("acquire store operation gate")
	}
	storeMigMu.Lock()
	storeMigCancel = cancelMigration
	storeMigDone = done
	storeMigMu.Unlock()

	go func() {
		<-migrationCtx.Done()
		releaseExclusive(storeOperations)
		storeMigMu.Lock()
		storeMigCancel = nil
		storeMigDone = nil
		close(done)
		storeMigMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := CloseStoreContext(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if migrationCtx.Err() == nil {
		t.Fatal("store migration was not canceled before close")
	}
	if err := Reload(context.Background()); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("reload after close error = %v, want %v", err, ErrStoreBusy)
	}
}

func TestStoreOperationWaitsRespectContext(t *testing.T) {
	if !storeOperations.TryAcquire(storeOperationGateWeight) {
		t.Fatal("acquire store operation gate")
	}
	defer releaseExclusive(storeOperations)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := InspectStorage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("inspect error = %v, want context canceled", err)
	}
	if err := Reload(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reload error = %v, want context canceled", err)
	}
	if err := CloseStoreContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("close error = %v, want context canceled", err)
	}
}

func installTestStore(t *testing.T, s *Store) {
	t.Helper()
	storeMigMu.Lock()
	previousClosing := storeClosing
	storeClosing = false
	storeMigMu.Unlock()
	storeMu.Lock()
	previous := store
	previousFingerprint := storeFingerprint
	store = s
	storeFingerprint = "test|memory"
	storeMu.Unlock()
	t.Cleanup(func() {
		storeMigMu.Lock()
		storeClosing = previousClosing
		storeMigMu.Unlock()
		storeMu.Lock()
		store = previous
		storeFingerprint = previousFingerprint
		storeMu.Unlock()
		_ = s.Close()
	})
}
