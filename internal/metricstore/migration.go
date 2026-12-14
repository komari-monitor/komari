package metricstore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/internal/config"
	logger "github.com/komari-monitor/komari/utils/log"
)

const storeMigrationBatchSize = 500

type StoreMigrationProgress struct {
	Status         string    `json:"status"`
	SourceDriver   string    `json:"source_driver"`
	SourceDSN      string    `json:"source_dsn"`
	TargetDriver   string    `json:"target_driver"`
	TargetDSN      string    `json:"target_dsn"`
	TotalMetrics   int       `json:"total_metrics"`
	CurrentMetric  string    `json:"current_metric"`
	MetricsDone    int       `json:"metrics_done"`
	MigratedPoints int64     `json:"migrated_points"`
	StartTime      time.Time `json:"start_time"`
	EndTime        time.Time `json:"end_time"`
	Error          string    `json:"error,omitempty"`
}

var (
	storeMigMu       sync.Mutex
	storeMigProgress StoreMigrationProgress
	storeMigCancel   context.CancelFunc
	storeMigDone     chan struct{}
	storeClosing     bool
)

func IsStoreMigrationRunning() bool {
	storeMigMu.Lock()
	defer storeMigMu.Unlock()
	return storeMigCancel != nil
}

func GetStoreMigrationProgress() StoreMigrationProgress {
	storeMigMu.Lock()
	defer storeMigMu.Unlock()
	return storeMigProgress
}

func ResolveStoreMigrationSourceFingerprint(driver, dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn != "" {
		return fmt.Sprintf("%s|%s", ResolveDriverFromConfig(driver, dsn), dsn)
	}
	if saved, _ := config.GetAs[string](MigrationTargetKey, ""); saved != "" {
		return saved
	}
	return targetFingerprint(&MetricStoreConfig{Driver: "sqlite", DSN: "./data/metrics.db"})
}

func StartStoreMigration(sourceDriver, sourceDSN string) error {
	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return fmt.Errorf("failed to load metric store config: %w", err)
	}
	targetFP := targetFingerprint(cfg)
	sourceFP := ResolveStoreMigrationSourceFingerprint(sourceDriver, sourceDSN)
	if sourceFP == targetFP {
		return fmt.Errorf("source and target metrics database are the same; nothing to migrate")
	}
	srcCfg, err := configFromFingerprint(sourceFP, cfg)
	if err != nil {
		return fmt.Errorf("resolve source metrics store: %w", err)
	}
	if !storeOperations.TryAcquire(storeOperationGateWeight) {
		return ErrStoreBusy
	}
	handedOff := false
	defer func() {
		if !handedOff {
			releaseExclusive(storeOperations)
		}
	}()

	storeMu.RLock()
	dst, activeFP := store, storeFingerprint
	storeMu.RUnlock()
	if dst == nil {
		return ErrStoreNotInitialized
	}
	if activeFP != targetFP {
		return fmt.Errorf("active metric store does not match the configured migration target; wait for hot reload and retry")
	}

	storeMigMu.Lock()
	if storeClosing {
		storeMigMu.Unlock()
		return ErrStoreBusy
	}
	if storeMigCancel != nil {
		storeMigMu.Unlock()
		return fmt.Errorf("a store migration is already in progress")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	storeMigCancel, storeMigDone = cancel, done
	storeMigProgress = StoreMigrationProgress{
		Status:       "running",
		SourceDriver: string(ResolveDriverFromConfig(srcCfg.Driver, srcCfg.DSN)),
		SourceDSN:    maskDSN(srcCfg.DSN),
		TargetDriver: string(ResolveDriverFromConfig(cfg.Driver, cfg.DSN)),
		TargetDSN:    maskDSN(cfg.DSN),
		StartTime:    time.Now().UTC(),
	}
	storeMigMu.Unlock()

	handedOff = true
	go runStoreMigration(ctx, cancel, done, srcCfg, cfg, dst, targetFP)
	return nil
}

func runStoreMigration(ctx context.Context, cancel context.CancelFunc, done chan struct{}, srcCfg, cfg *MetricStoreConfig, dst *Store, targetFP string) {
	defer func() {
		cancel()
		releaseExclusive(storeOperations)
		storeMigMu.Lock()
		storeMigCancel, storeMigDone = nil, nil
		close(done)
		storeMigMu.Unlock()
	}()

	sc, err := buildStoreConfig(srcCfg, true)
	if err != nil {
		finishStoreMigration("failed", fmt.Errorf("open source metrics store: %w", err))
		return
	}
	src, err := Open(ctx, sc)
	if err != nil {
		finishStoreMigration("failed", fmt.Errorf("open source metrics store: %w", err))
		return
	}
	defer src.Close()

	observe := func(name string, idx, total int, added int64) {
		storeMigMu.Lock()
		storeMigProgress.CurrentMetric = name
		storeMigProgress.MetricsDone = idx
		storeMigProgress.TotalMetrics = total
		storeMigProgress.MigratedPoints += added
		storeMigMu.Unlock()
	}

	total, err := migrateBetweenStores(ctx, src, dst, observe)
	if err != nil {
		if ctx.Err() != nil {
			finishStoreMigration("canceled", nil)
			logger.Warnf("metricstore", "[store-migration] canceled after %d points", total)
			return
		}
		finishStoreMigration("failed", err)
		return
	}
	if err := config.Set(MigrationTargetKey, targetFP); err != nil {
		logger.Errorf("metricstore", "[store-migration] failed to persist migration target fingerprint: %v", err)
	}
	finishStoreMigration("completed", nil)
	logger.Infof("metricstore", "[store-migration] completed via API (%d points) target_driver=%s", total, ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
}

func finishStoreMigration(status string, err error) {
	storeMigMu.Lock()
	defer storeMigMu.Unlock()
	storeMigProgress.Status = status
	storeMigProgress.EndTime = time.Now().UTC()
	if err != nil {
		storeMigProgress.Error = err.Error()
	}
	if status == "completed" && storeMigProgress.TotalMetrics > 0 {
		storeMigProgress.MetricsDone = storeMigProgress.TotalMetrics
	}
}

func CancelStoreMigration() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	storeMigMu.Lock()
	stop, done := storeMigCancel, storeMigDone
	storeMigMu.Unlock()
	if stop == nil {
		return fmt.Errorf("no store migration is currently running")
	}
	return awaitStoreMigrationStop(ctx, stop, done)
}

func StopStoreMigrationForShutdown(ctx context.Context) error {
	storeMigMu.Lock()
	storeClosing = true
	stop, done := storeMigCancel, storeMigDone
	storeMigMu.Unlock()
	if stop == nil {
		return nil
	}
	return awaitStoreMigrationStop(ctx, stop, done)
}

func awaitStoreMigrationStop(ctx context.Context, stop context.CancelFunc, done <-chan struct{}) error {
	stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for store migration to cancel: %w", ctx.Err())
	}
}

func clearStoreClosing() {
	storeMigMu.Lock()
	storeClosing = false
	storeMigMu.Unlock()
}

func isStoreClosing() bool {
	storeMigMu.Lock()
	defer storeMigMu.Unlock()
	return storeClosing
}

func configFromFingerprint(fp string, base *MetricStoreConfig) (*MetricStoreConfig, error) {
	driver, dsn, ok := strings.Cut(fp, "|")
	if !ok || strings.TrimSpace(driver) == "" {
		return nil, fmt.Errorf("invalid target fingerprint: %q", fp)
	}
	out := *base
	out.Driver, out.DSN = driver, dsn
	return &out, nil
}

type storeMigrationObserver func(currentMetric string, metricIndex, totalMetrics int, addedPoints int64)

func migrateBetweenStores(ctx context.Context, src, dst *Store, observe storeMigrationObserver) (int64, error) {
	if src == nil || dst == nil {
		return 0, fmt.Errorf("source or destination metric store is nil")
	}
	defs, err := src.ListMetrics(ctx)
	if err != nil {
		return 0, fmt.Errorf("list source metrics: %w", err)
	}
	var total int64
	for i, def := range defs {
		if observe != nil {
			observe(def.Name, i, len(defs), 0)
		}
		if err := dst.UpsertMetric(ctx, def); err != nil {
			return total, fmt.Errorf("upsert metric %q on target: %w", def.Name, err)
		}
		if def.RetentionDays == 0 {
			continue
		}
		var migrated int64
		_, err := src.ExportRollups(ctx, def.Name, storeMigrationBatchSize, func(batch []PersistedRollup) error {
			if err := dst.ImportRollups(ctx, batch); err != nil {
				return fmt.Errorf("write metric %q rollup batch to target: %w", def.Name, err)
			}
			n := int64(len(batch))
			migrated += n
			total += n
			if observe != nil {
				observe(def.Name, i, len(defs), n)
			}
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("export metric %q rollups: %w", def.Name, err)
		}
		if migrated > 0 {
			logger.Infof("metricstore", "[store-migration] metric %q: migrated %d rollups", def.Name, migrated)
		}
	}
	return total, nil
}
