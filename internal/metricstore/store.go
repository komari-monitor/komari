package metricstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	logger "github.com/komari-monitor/komari/utils/log"

	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/metric"
)

var (
	store                *metric.Store
	storeFingerprint     string
	storeConnFingerprint string
	storeMu              sync.RWMutex
	storeInitMu          sync.Mutex
	storeOperations      = newStoreOperationGate()
	compactOperations    = newStoreOperationGate()
)

var ErrCompactInProgress = errors.New("metric store compact already in progress")

// ErrStructureUpgradeRequired reports that the configured store must be
// migrated by the restricted startup guide before it can be opened normally.
var ErrStructureUpgradeRequired = errors.New("metric store structure upgrade is required")

// openStore 按配置打开 metric store 并创建指标定义。
func openStore(ctx context.Context, cfg *MetricStoreConfig) (*metric.Store, error) {
	return openStoreWithDefaultRetention(ctx, cfg, defaultBuiltinMetricRetentionDays)
}

func openStoreWithDefaultRetention(ctx context.Context, cfg *MetricStoreConfig, defaultRetentionDays int) (*metric.Store, error) {
	metricCfg, err := buildMetricConfig(cfg, true)
	if err != nil {
		return nil, err
	}

	s, err := metric.Open(ctx, metricCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to open metric store: %w", err)
	}

	if err := createMetricDefinitionsWithDefaultRetention(ctx, s, defaultRetentionDays); err != nil {
		s.Close()
		return nil, fmt.Errorf("failed to create metric definitions: %w", err)
	}

	return s, nil
}

// OpenStoreForMigration opens an isolated target and uses the legacy data span
// as the initial retention for definitions that do not exist yet. Existing
// definitions keep their configured retention, including an explicit zero.
func OpenStoreForMigration(ctx context.Context, cfg *MetricStoreConfig, legacyRetentionDays int) (*metric.Store, error) {
	if legacyRetentionDays < defaultBuiltinMetricRetentionDays {
		legacyRetentionDays = defaultBuiltinMetricRetentionDays
	}
	return openStoreWithDefaultRetention(ctx, cfg, legacyRetentionDays)
}

// TestConnection 使用给定配置尝试连接 metrics 数据库（不影响当前运行的 store）。
// 仅打开连接并 Ping，不执行自动建表，连接成功后立即关闭。失败时返回可读错误。
func TestConnection(ctx context.Context, cfg *MetricStoreConfig) error {
	s, err := openWithoutMigration(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Ping(ctx)
}

// InitializeStore 初始化 metric store（启动时调用，可在失败后重试）。
func InitializeStore() error {
	storeInitMu.Lock()
	defer storeInitMu.Unlock()

	// A previous failed connection must remain retryable. The old sync.Once
	// implementation consumed the one-time call on failure and returned nil on
	// every later call while the store was still nil.
	storeMu.RLock()
	initialized := store != nil
	storeMu.RUnlock()
	if initialized {
		return nil
	}

	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return fmt.Errorf("failed to load metric store config: %w", err)
	}

	// metric store 始终启用；未配置时默认 SQLite（./data/metrics.db）。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}

	activateStore(s, targetFingerprint(cfg), connectionFingerprint(cfg), "initialization")
	clearStoreClosing()

	logger.Infof("metricstore", "Metric store initialized successfully (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
	return nil
}

// RecoverStore opens, persists, and activates a replacement store selected
// from the restricted recovery page. It records that target as the current
// manual-migration source, but does not copy data from the unavailable store.
func RecoverStore(ctx context.Context, cfg *MetricStoreConfig) error {
	storeInitMu.Lock()
	defer storeInitMu.Unlock()
	if err := storeOperations.Acquire(ctx); err != nil {
		return fmt.Errorf("wait for metric store operations before recovery: %w", err)
	}
	defer storeOperations.Release()
	if isStoreClosing() {
		return ErrStoreBusy
	}

	recovered := *cfg
	recovered.DSN = strings.TrimSpace(recovered.DSN)
	recovered.Driver = string(ResolveDriverFromConfig(recovered.Driver, recovered.DSN))
	target := targetFingerprint(&recovered)
	restructureRequired, err := structureUpgradeRequiredForConfig(ctx, &recovered)
	if err != nil {
		return err
	}
	if restructureRequired {
		if err := saveRecoveredTarget(&recovered, target); err != nil {
			return err
		}
		logger.Infof("metricstore", "Metric store connection recovered; structure upgrade is required (driver=%s)", recovered.Driver)
		return nil
	}
	s, err := openStore(ctx, &recovered)
	if err != nil {
		return err
	}
	if err := saveRecoveredTarget(&recovered, target); err != nil {
		_ = s.Close()
		return err
	}
	activateStore(s, target, connectionFingerprint(&recovered), "recovery")
	clearStoreClosing()
	logger.Infof("metricstore", "Metric store recovered successfully (driver=%s)", recovered.Driver)
	return nil
}

// saveRecoveredTarget persists the recovered connection and records it as the
// default source for the next manual store migration.
func saveRecoveredTarget(cfg *MetricStoreConfig, target string) error {
	if err := config.SetMany(map[string]any{
		MetricDBDriverKey:  cfg.Driver,
		MetricDBDSNKey:     cfg.DSN,
		MigrationTargetKey: target,
	}); err != nil {
		return fmt.Errorf("save recovered metric store config: %w", err)
	}
	return nil
}

// activateStore publishes s as the active store, then closes the store it
// replaced. Callers must hold the exclusive operation gate or storeInitMu.
func activateStore(s *metric.Store, fingerprint, connFingerprint, reason string) {
	storeMu.Lock()
	old := store
	store = s
	storeFingerprint = fingerprint
	storeConnFingerprint = connFingerprint
	storeMu.Unlock()
	if old == nil {
		return
	}
	if err := old.Close(); err != nil {
		logger.Errorf("metricstore", "Failed to close previous metric store during %s: %v", reason, err)
	}
}

// Reload 根据最新配置热重载 metric store，无需重启进程。
// 当仅修改 rollup 保留时长等策略（连接与表前缀不变）时，原位更新策略，不关闭连接也不丢弃
// 内存中的 raw / hot / 未封存 coarse 桶；当需要重建连接池但仍指向同一数据库时，先将旧实例
// 的 1 分钟热桶落盘，再打开新实例以从已持久化细粒度桶完整回填未封存 coarse 桶。
// 任何失败都会保留旧 store 不变。
//
// 注意：Reload 只切换运行中的连接，不会把旧目标（如 SQLite）中的历史数据
// 搬运到新目标（如 MySQL/PostgreSQL）。跨库数据迁移必须由管理员手动启动。
func Reload(ctx context.Context) error {
	if err := storeOperations.Acquire(ctx); err != nil {
		return fmt.Errorf("wait for metric store operations before reload: %w", err)
	}
	defer storeOperations.Release()
	if isStoreClosing() {
		return ErrStoreBusy
	}

	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return fmt.Errorf("failed to load metric store config: %w", err)
	}

	nextTarget := targetFingerprint(cfg)
	nextConn := connectionFingerprint(cfg)

	storeMu.RLock()
	current := store
	currentTarget := storeFingerprint
	currentConn := storeConnFingerprint
	storeMu.RUnlock()

	if current != nil && currentConn != "" && currentConn == nextConn && currentTarget == nextTarget {
		policy, err := rollupPolicyFromConfig(cfg)
		if err != nil {
			return err
		}
		if err := current.UpdateRollupPolicy(policy); err != nil {
			return err
		}
		logger.Infof("metricstore", "Metric store rollup policy updated in-place (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
		return nil
	}

	// Do not let the normal hot-reload path run AutoMigrate against an old
	// point-backed schema. That schema must go through the authenticated
	// structure-upgrade guide first; otherwise index creation can reference
	// columns such as resolution_id that do not exist yet.
	needsRestructure, err := structureUpgradeRequiredForConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("inspect metric store structure: %w", err)
	}
	if needsRestructure {
		return fmt.Errorf("%w before hot reload", ErrStructureUpgradeRequired)
	}

	// Rebuilding against the same target DB: flush in-memory minute buckets first
	// so openStore's hydration sees the complete recent window before cutover.
	if current != nil && currentTarget == nextTarget {
		if err := current.FlushAllHot(ctx); err != nil {
			logger.Errorf("metricstore", "Failed to flush hot rollups before reload: %v", err)
		}
	}

	// 用新配置打开并建表（内部已 Ping 校验连接，并自动回填未封存 coarse 桶）。
	s, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}

	activateStore(s, nextTarget, nextConn, "reload")
	logger.Infof("metricstore", "Metric store reloaded successfully (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
	return nil
}

// GetStore 获取 metric store 实例（如果未启用返回 nil）
func GetStore() *metric.Store {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return store
}

// CloseStoreContext stops the asynchronous store migration before taking the
// store write lock, so shutdown cannot wait forever on the migration's lease.
func CloseStoreContext(ctx context.Context) error {
	if err := StopStoreMigrationForShutdown(ctx); err != nil {
		clearStoreClosing()
		return err
	}
	if err := storeOperations.Acquire(ctx); err != nil {
		clearStoreClosing()
		return fmt.Errorf("wait for metric store operations before close: %w", err)
	}
	defer storeOperations.Release()

	storeMu.Lock()
	defer storeMu.Unlock()
	var err error
	if store != nil {
		err = store.Close()
		store = nil
	}
	storeFingerprint = ""
	storeConnFingerprint = ""
	return err
}
