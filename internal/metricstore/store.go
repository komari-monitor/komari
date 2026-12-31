package metricstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/sqlitetune"
	logger "github.com/komari-monitor/komari/utils/log"
	"golang.org/x/sync/semaphore"
)

const (
	definitionCacheTTL                  = time.Second
	defaultCleanupDeleteBatchSize       = 5000
	cleanupSeriesChunkSize              = 200
	defaultBuiltinRetentionDays         = 1
	storeOperationGateWeight      int64 = 1024
)

type Store struct {
	cfg           StoreConfig
	db            *sql.DB
	readDB        *sql.DB
	ownedDB       bool
	ownedReadDB   bool
	tables        tables
	maintenanceMu sync.RWMutex
	retentionMu   sync.RWMutex
	ingestMu      sync.Mutex
	coarseMu      sync.Mutex
	rollupViewMu  sync.RWMutex
	rawMu         sync.RWMutex
	raw           map[rawSeriesKey]*rawSeries
	hotMu         sync.RWMutex
	hot           map[hotRollupKey]*rollupBucket
	hotReplace    map[hotRollupKey]struct{}
	hotOldest     int64
	sealedMu      sync.Mutex
	sealedUpTo    map[time.Duration]int64
	mu            sync.RWMutex
	closed        bool
	defCacheMu    sync.Mutex
	defCache      map[string]int
	defCacheAt    time.Time
	defCacheGen   uint64
	cleanupBatch  int
	policy        atomic.Pointer[RollupPolicy]
}

func Open(ctx context.Context, cfg StoreConfig) (*Store, error) {
	if cfg.TablePrefix == "" {
		cfg.TablePrefix = "metric_"
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Driver == DriverSQLite {
		var err error
		if cfg, err = prepareSQLiteConfig(cfg); err != nil {
			return nil, err
		}
	}

	s := &Store{
		cfg:        cfg,
		tables:     newTables(cfg.TablePrefix),
		raw:        make(map[rawSeriesKey]*rawSeries),
		hot:        make(map[hotRollupKey]*rollupBucket),
		hotReplace: make(map[hotRollupKey]struct{}),
		hotOldest:  math.MaxInt64,
		sealedUpTo: make(map[time.Duration]int64),
	}
	initPolicy := cloneRollupPolicy(cfg.RollupPolicy)
	s.policy.Store(&initPolicy)

	if cfg.DB != nil {
		s.db = cfg.DB
	} else if cfg.Driver == DriverSQLite {
		db, err := sqlitetune.Open(cfg.DSN, sqliteTuneOpts(cfg, cfg.CacheSizeKB))
		if err != nil {
			return nil, err
		}
		s.db, s.ownedDB = db, true
	} else {
		db, err := sql.Open(cfg.sqlDriverName(), cfg.DSN)
		if err != nil {
			return nil, err
		}
		s.db, s.ownedDB = db, true
	}
	if cfg.MaxOpenConns > 0 {
		s.db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		s.db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		s.db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}

	pingCtx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()
	if err := s.db.PingContext(pingCtx); err != nil {
		s.closeDBs()
		return nil, err
	}
	if cfg.Driver == DriverSQLite && cfg.DB != nil {
		if err := sqlitetune.Apply(ctx, s.db, sqliteTuneOpts(cfg, cfg.CacheSizeKB)); err != nil {
			s.closeDBs()
			return nil, err
		}
	}
	if cfg.Driver == DriverSQLite && cfg.ReadPoolSize > 1 && cfg.DB == nil && !isMemoryDSN(cfg.DSN) {
		readCache := cfg.CacheSizeKB
		if cfg.ReadPoolCacheSizeKB > 0 {
			readCache = cfg.ReadPoolCacheSizeKB
		}
		rdb, err := sqlitetune.Open(cfg.DSN, sqliteTuneOpts(cfg, readCache))
		if err != nil {
			s.closeDBs()
			return nil, err
		}
		rdb.SetMaxOpenConns(cfg.ReadPoolSize)
		rdb.SetMaxIdleConns(cfg.ReadPoolSize)
		if cfg.ConnMaxLifetime > 0 {
			rdb.SetConnMaxLifetime(cfg.ConnMaxLifetime)
		}
		if cfg.ReadPoolConnMaxIdleTime > 0 {
			rdb.SetConnMaxIdleTime(cfg.ReadPoolConnMaxIdleTime)
		}
		if err := rdb.PingContext(pingCtx); err != nil {
			_ = rdb.Close()
			s.closeDBs()
			return nil, err
		}
		s.readDB, s.ownedReadDB = rdb, true
	}

	if cfg.AutoMigrate {
		if err := s.Migrate(ctx); err != nil {
			s.closeDBs()
			return nil, err
		}
	}
	return s, nil
}

func sqliteTuneOpts(cfg StoreConfig, cacheKB int) sqlitetune.Options {
	return sqlitetune.Options{
		ForeignKeys:           true,
		BusyTimeout:           cfg.BusyTimeout,
		CacheSizeKB:           cacheKB,
		CacheSpill:            true,
		WALAutoCheckpoint:     cfg.WALAutoCheckpoint,
		JournalSizeLimitBytes: cfg.JournalSizeLimitBytes,
		Synchronous:           sqlitetune.SynchronousNormal,
	}
}

func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func (s *Store) closeDBs() {
	if s.ownedReadDB && s.readDB != nil {
		_ = s.readDB.Close()
	}
	if s.ownedDB && s.db != nil {
		_ = s.db.Close()
	}
}

func (s *Store) Close() error {
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var firstErr error
	flushCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := s.flushAllHotRollups(flushCtx); err != nil {
		firstErr = err
	}
	cancel()
	s.rawMu.Lock()
	s.raw = nil
	s.rawMu.Unlock()
	if s.ownedReadDB && s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ownedDB && s.db != nil {
		if err := s.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Store) ensureOpen() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return ErrClosed
	}
	return nil
}

func (s *Store) Driver() Driver                       { return s.cfg.Driver }
func (s *Store) MaintenanceAction() MaintenanceAction { return s.cfg.Driver.maintenanceAction() }

func (s *Store) Ping(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	return s.db.PingContext(ctx)
}

func (s *Store) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	return s.reader().QueryContext(ctx, query, args...)
}

func (s *Store) QueryReadOnlyContext(ctx context.Context, query string, args ...any) (*sql.Rows, func(), error) {
	if err := s.ensureOpen(); err != nil {
		return nil, nil, err
	}
	if s.cfg.Driver == DriverSQLite {
		return sqlitetune.QueryReadOnlyContext(ctx, s.reader(), query, args...)
	}
	tx, err := s.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	return rows, func() { _ = tx.Rollback() }, nil
}

func (s *Store) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	defer s.invalidateDefCache()
	return s.db.ExecContext(ctx, query, args...)
}

func cloneRollupPolicy(p RollupPolicy) RollupPolicy {
	c := p
	if len(p.Tiers) > 0 {
		c.Tiers = append([]RollupTier(nil), p.Tiers...)
	}
	return c
}

func (s *Store) rollupPolicy() RollupPolicy {
	if p := s.policy.Load(); p != nil {
		return *p
	}
	return s.cfg.RollupPolicy
}

func (s *Store) UpdateRollupPolicy(policy RollupPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	c := cloneRollupPolicy(policy)
	s.policy.Store(&c)
	s.invalidateDefCache()
	s.resetSealedCursors()
	return nil
}

func (s *Store) invalidateDefCache() {
	s.defCacheMu.Lock()
	s.defCache = nil
	s.defCacheGen++
	s.defCacheMu.Unlock()
}

func (s *Store) metricRetentions(ctx context.Context, reload bool) (map[string]int, error) {
	s.defCacheMu.Lock()
	cached, gen := s.defCache, s.defCacheGen
	fresh := cached != nil && time.Since(s.defCacheAt) < definitionCacheTTL
	s.defCacheMu.Unlock()
	if fresh && !reload {
		return cached, nil
	}
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return nil, err
	}
	ret := make(map[string]int, len(defs))
	for _, d := range defs {
		ret[d.Name] = d.RetentionDays
	}
	s.defCacheMu.Lock()
	if s.defCacheGen == gen {
		s.defCache, s.defCacheAt = ret, time.Now()
	}
	s.defCacheMu.Unlock()
	return ret, nil
}

func (s *Store) CreateMetric(ctx context.Context, def Definition) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	def = def.withDefaults()
	if err := def.Validate(); err != nil {
		return err
	}
	defer s.invalidateDefCache()
	if _, err := s.GetMetric(ctx, def.Name); err == nil {
		return fmt.Errorf("%w: metric %q", ErrAlreadyExists, def.Name)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	meta, err := encodeMap(def.Metadata)
	if err != nil {
		return err
	}
	now := timeMillis(time.Now())
	_, err = s.db.ExecContext(ctx, s.cfg.Driver.insertDefOnlySQL(s.tables),
		def.Name, string(def.Type), def.Unit, def.Description, def.RetentionDays, meta, now, now)
	if err != nil && isUniqueViolation(err) {
		return fmt.Errorf("%w: metric %q", ErrAlreadyExists, def.Name)
	}
	return err
}

func (s *Store) UpsertMetric(ctx context.Context, def Definition) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	def = def.withDefaults()
	if err := def.Validate(); err != nil {
		return err
	}
	if def.RetentionDays == 0 {
		s.retentionMu.Lock()
		defer s.retentionMu.Unlock()
	}
	defer s.invalidateDefCache()
	meta, err := encodeMap(def.Metadata)
	if err != nil {
		return err
	}
	now := timeMillis(time.Now())
	if _, err = s.db.ExecContext(ctx, s.cfg.Driver.insertDefSQL(s.tables),
		def.Name, string(def.Type), def.Unit, def.Description, def.RetentionDays, meta, now, now); err != nil || def.RetentionDays != 0 {
		return err
	}
	_, err = s.deleteSeriesLocked(ctx, Query{MetricName: def.Name})
	return err
}

func (s *Store) GetMetric(ctx context.Context, name string) (Definition, error) {
	if err := s.ensureOpen(); err != nil {
		return Definition{}, err
	}
	if strings.TrimSpace(name) == "" {
		return Definition{}, fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	row := s.reader().QueryRowContext(ctx, fmt.Sprintf(
		"SELECT name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli FROM %s WHERE name = %s",
		s.tables.definitions, s.cfg.Driver.placeholder(1)), name)
	def, err := scanDefinition(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Definition{}, ErrNotFound
	}
	return def, err
}

func (s *Store) GetMetrics(ctx context.Context, names []string) (map[string]Definition, error) {
	return s.loadBatchDefinitions(ctx, names, false)
}

func (s *Store) GetMetricsCompact(ctx context.Context, names []string) (map[string]Definition, error) {
	return s.loadBatchDefinitions(ctx, names, true)
}

func (s *Store) loadBatchDefinitions(ctx context.Context, names []string, compact bool) (map[string]Definition, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return map[string]Definition{}, nil
	}
	args := make([]any, 0, len(names))
	inClause := appendPlaceholders(s.cfg.Driver, &args, names)
	cols := "name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli"
	if compact {
		cols = "name, type, retention_days"
	}
	rows, err := s.reader().QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE name IN (%s) ORDER BY name ASC", cols, s.tables.definitions, inClause), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Definition, len(names))
	for rows.Next() {
		var def Definition
		if compact {
			err = rows.Scan(&def.Name, &def.Type, &def.RetentionDays)
		} else {
			def, err = scanDefinition(rows)
		}
		if err != nil {
			return nil, err
		}
		out[def.Name] = def
	}
	return out, rows.Err()
}

func (s *Store) ListMetrics(ctx context.Context) ([]Definition, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	rows, err := s.reader().QueryContext(ctx, fmt.Sprintf(
		"SELECT name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli FROM %s ORDER BY name ASC",
		s.tables.definitions))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Definition
	for rows.Next() {
		def, err := scanDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	return out, rows.Err()
}

func (s *Store) DeleteMetric(ctx context.Context, name string) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	defer s.invalidateDefCache()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	d := s.cfg.Driver
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE series_id IN (SELECT id FROM %s WHERE metric_name = %s)", s.tables.rollups, s.tables.series, d.placeholder(1)), name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE name = %s", s.tables.definitions, d.placeholder(1)), name); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.deleteRawPoints(name, "", nil)
	_, err = s.deleteHotRollups(name, "", nil, nil)
	return err
}

func (s *Store) UpdateMetricRetention(ctx context.Context, name string, retentionDays int) (Definition, error) {
	if err := s.ensureOpen(); err != nil {
		return Definition{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || retentionDays < 0 {
		return Definition{}, fmt.Errorf("%w: invalid metric name or retention days", ErrInvalidArgument)
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	defer s.invalidateDefCache()
	d := s.cfg.Driver
	res, err := s.db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET retention_days = %s, updated_at_milli = %s WHERE name = %s",
		s.tables.definitions, d.placeholder(1), d.placeholder(2), d.placeholder(3)), retentionDays, timeMillis(time.Now()), name)
	if err != nil {
		return Definition{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Definition{}, err
	} else if n == 0 {
		return Definition{}, fmt.Errorf("%w: metric %q", ErrNotFound, name)
	}
	s.resetSealedCursors()
	return s.GetMetric(ctx, name)
}

func (s *Store) DeleteMetricDataIfDisabled(ctx context.Context, name string) (bool, error) {
	if err := s.ensureOpen(); err != nil {
		return false, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false, fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	d := s.cfg.Driver
	var retentionDays int
	if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT retention_days FROM %s WHERE name = %s", s.tables.definitions, d.placeholder(1)), name).Scan(&retentionDays); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("%w: metric %q", ErrNotFound, name)
		}
		return false, err
	}
	if retentionDays != 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE series_id IN (SELECT id FROM %s WHERE metric_name = %s)", s.tables.rollups, s.tables.series, d.placeholder(1)), name); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.deleteRawPoints(name, "", nil)
	_, err = s.deleteHotRollups(name, "", nil, nil)
	return err == nil, err
}

func (s *Store) DeleteEntity(ctx context.Context, entityID string) (int64, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(entityID) == "" {
		return 0, fmt.Errorf("%w: entity id is required", ErrInvalidArgument)
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	d := s.cfg.Driver
	res, err := s.db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE series_id IN (SELECT id FROM %s WHERE entity_id = %s)", s.tables.rollups, s.tables.series, d.placeholder(1)), entityID)
	if err != nil {
		return 0, err
	}
	rollups, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	raw := s.deleteRawPoints("", entityID, nil)
	hot, hotErr := s.deleteHotRollups("", entityID, nil, nil)
	return rollups + raw + hot, hotErr
}

func (s *Store) DeleteSeries(ctx context.Context, filter Query) (int64, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(filter.MetricName) == "" {
		return 0, fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	return s.deleteSeriesLocked(ctx, filter)
}

func (s *Store) deleteSeriesLocked(ctx context.Context, filter Query) (int64, error) {
	d := s.cfg.Driver
	args := []any{filter.MetricName}
	parts := []string{"metric_name = " + d.placeholder(1)}
	if strings.TrimSpace(filter.EntityID) != "" {
		args = append(args, filter.EntityID)
		parts = append(parts, "entity_id = "+d.placeholder(len(args)))
	}
	for _, k := range sortedKeys(filter.Tags) {
		args = append(args, filter.Tags[k])
		parts = append(parts, d.jsonExtractEquals("tags", k, d.placeholder(len(args))))
	}
	res, err := s.db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE series_id IN (SELECT id FROM %s WHERE %s)", s.tables.rollups, s.tables.series, strings.Join(parts, " AND ")), args...)
	if err != nil {
		return 0, err
	}
	rollups, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	raw := s.deleteRawPoints(filter.MetricName, filter.EntityID, filter.Tags)
	hot, hotErr := s.deleteHotRollups(filter.MetricName, filter.EntityID, filter.Tags, nil)
	return rollups + raw + hot, hotErr
}

func (s *Store) Write(ctx context.Context, point Point) error {
	return s.WriteBatch(ctx, []Point{point})
}

func (s *Store) WriteBatch(ctx context.Context, points []Point) error {
	if err := s.ensureOpen(); err != nil || len(points) == 0 {
		return err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	points, err := s.filterDisabledMetricPoints(ctx, points)
	if err != nil || len(points) == 0 {
		return err
	}
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	prepared, err := preparePoints(points)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	rebuild := s.writeRawPoints(prepared, now)
	return s.writePreparedHotRollups(ctx, prepared, now, rebuild)
}

func (s *Store) filterDisabledMetricPoints(ctx context.Context, points []Point) ([]Point, error) {
	ret, err := s.metricRetentions(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, p := range points {
		if _, ok := ret[p.MetricName]; !ok {
			if ret, err = s.metricRetentions(ctx, true); err != nil {
				return nil, err
			}
			break
		}
	}
	filtered := make([]Point, 0, len(points))
	for _, p := range points {
		days, ok := ret[p.MetricName]
		if !ok {
			return nil, fmt.Errorf("%w: metric %q", ErrNotFound, p.MetricName)
		}
		if days > 0 {
			filtered = append(filtered, p)
		}
	}
	return filtered, nil
}

func (s *Store) Query(ctx context.Context, query Query) ([]Point, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	return s.queryRawPoints(ctx, query.normalized())
}

func (s *Store) QueryBatch(ctx context.Context, query BatchQuery) (map[string][]Point, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	return s.queryRawPointsBatch(ctx, query.normalized())
}

func (s *Store) CountEntities(ctx context.Context, metricNames []string) (int, error) {
	if err := s.ensureOpen(); err != nil || len(metricNames) == 0 {
		return 0, err
	}
	args := make([]any, 0, len(metricNames))
	inClause := appendPlaceholders(s.cfg.Driver, &args, metricNames)
	var count int
	err := s.reader().QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(DISTINCT entity_id) FROM %s WHERE metric_name IN (%s)", s.tables.series, inClause), args...).Scan(&count)
	return count, err
}

func (s *Store) LatestBefore(ctx context.Context, metricName, entityID string, before time.Time) (Point, bool, error) {
	if err := s.ensureOpen(); err != nil {
		return Point{}, false, err
	}
	if strings.TrimSpace(metricName) == "" || strings.TrimSpace(entityID) == "" || before.IsZero() {
		return Point{}, false, fmt.Errorf("%w: metric name, entity id, and before time are required", ErrInvalidArgument)
	}
	end := before.Add(-time.Nanosecond)
	rows, err := s.Query(ctx, Query{MetricName: metricName, EntityID: entityID, Start: time.Unix(0, 0), End: end, Order: OrderDesc, Limit: 1})
	if err != nil {
		return Point{}, false, err
	}
	var latest Point
	found := len(rows) > 0
	if found {
		latest = rows[0]
	}

	s.rollupViewMu.RLock()
	defer s.rollupViewMu.RUnlock()
	endMS := end.UTC().UnixMilli()
	d := s.cfg.Driver
	for _, tr := range s.rollupPolicy().Tiers {
		var val float64
		var ts int64
		var rawTags, rawLabels any
		err := s.reader().QueryRowContext(ctx, fmt.Sprintf(`SELECT r.last_val, r.last_ts_milli, s.tags, l.labels
			FROM %s r JOIN %s s ON s.id = r.series_id JOIN %s l ON l.id = r.label_id
			WHERE r.series_id IN (SELECT id FROM %s WHERE metric_name = %s AND entity_id = %s)
			  AND r.resolution_id IN (SELECT id FROM %s WHERE resolution_milli = %s)
			  AND r.last_ts_milli <= %s ORDER BY r.last_ts_milli DESC LIMIT 1`,
			s.tables.rollups, s.tables.series, s.tables.labels, s.tables.series,
			d.placeholder(1), d.placeholder(2), s.tables.resolutions, d.placeholder(3), d.placeholder(4)),
			metricName, entityID, tr.Interval.Milliseconds(), endMS).Scan(&val, &ts, &rawTags, &rawLabels)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return Point{}, false, err
		}
		if found && ts <= latest.Timestamp.UnixMilli() {
			continue
		}
		tags, err := decodeMap(rawTags)
		if err != nil {
			return Point{}, false, err
		}
		labels, err := decodeMap(rawLabels)
		if err != nil {
			return Point{}, false, err
		}
		latest, found = Point{MetricName: metricName, EntityID: entityID, Timestamp: fromMillis(ts), Value: val, Tags: tags, Labels: labels}, true
	}

	s.hotMu.RLock()
	for k, b := range s.hot {
		if k.metricName != metricName || k.entityID != entityID || b.count == 0 || b.lastTS > endMS {
			continue
		}
		if found && b.lastTS <= latest.Timestamp.UnixMilli() {
			continue
		}
		tags, _ := decodeMapString(b.tagsJSON)
		labels, _ := decodeMapString(b.labelsJSON)
		latest, found = Point{MetricName: metricName, EntityID: entityID, Timestamp: fromMillis(b.lastTS), Value: b.lastVal, Tags: tags, Labels: labels}, true
	}
	s.hotMu.RUnlock()
	return latest, found, nil
}

func (s *Store) DeleteBefore(ctx context.Context, metricName string, before time.Time) (int64, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	if before.IsZero() {
		return 0, fmt.Errorf("%w: before time is required", ErrInvalidArgument)
	}
	before = before.UTC()
	var seriesIDs []int64
	filterByMetric := strings.TrimSpace(metricName) != ""
	if filterByMetric {
		var err error
		if seriesIDs, err = s.lookupSeriesIDsByMetrics(ctx, []string{metricName}); err != nil {
			return 0, err
		}
	}
	var deleted int64
	if !filterByMetric || len(seriesIDs) > 0 {
		for _, tr := range s.rollupPolicy().Tiers {
			rid, ok, err := s.lookupResolutionID(ctx, tr.Interval)
			if err != nil || !ok {
				if err != nil {
					return deleted, err
				}
				continue
			}
			cutoff := bucketStartMillis(before.UnixMilli(), tr.Interval.Milliseconds())
			n, err := s.deleteRollupsInBatches(ctx, &rid, seriesIDs, &cutoff)
			deleted += n
			if err != nil {
				return deleted, err
			}
		}
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	if err := s.ensureOpen(); err != nil {
		return deleted, err
	}
	raw := s.deleteRawBefore(metricName, before.UnixMilli())
	hotCutoff := fromMillis(bucketStartMillis(before.UnixMilli(), time.Minute.Milliseconds()))
	hot, hotErr := s.deleteHotRollups(metricName, "", nil, &hotCutoff)
	return deleted + raw + hot, hotErr
}

func (s *Store) CleanupExpired(ctx context.Context, now time.Time) (int64, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return 0, err
	}
	type groupKey struct {
		interval    time.Duration
		beforeMilli int64
		all         bool
	}
	groups := make(map[groupKey][]string)
	var disabled []string
	now = now.UTC()
	basePolicy := s.rollupPolicy()
	for _, def := range defs {
		if def.RetentionDays == 0 {
			disabled = append(disabled, def.Name)
			continue
		}
		mp := basePolicy.withMetricRetention(time.Duration(def.RetentionDays) * 24 * time.Hour)
		retained := make(map[time.Duration]time.Duration, len(mp.Tiers))
		for _, tr := range mp.Tiers {
			retained[tr.Interval] = tr.Retention
		}
		for _, tr := range basePolicy.Tiers {
			ret, keep := retained[tr.Interval]
			if !keep {
				groups[groupKey{interval: tr.Interval, all: true}] = append(groups[groupKey{interval: tr.Interval, all: true}], def.Name)
				continue
			}
			before := bucketStartMillis(now.Add(-ret).UnixMilli(), tr.Interval.Milliseconds())
			gk := groupKey{interval: tr.Interval, beforeMilli: before}
			groups[gk] = append(groups[gk], def.Name)
		}
	}

	var total int64
	if len(disabled) > 0 {
		s.retentionMu.Lock()
		if err := s.ensureOpen(); err != nil {
			s.retentionMu.Unlock()
			return total, err
		}
		for _, name := range disabled {
			total += s.deleteRawPoints(name, "", nil)
			hot, hotErr := s.deleteHotRollups(name, "", nil, nil)
			total += hot
			if hotErr != nil {
				s.retentionMu.Unlock()
				return total, hotErr
			}
		}
		s.retentionMu.Unlock()
		if sids, err := s.lookupSeriesIDsByMetrics(ctx, disabled); err != nil {
			return total, err
		} else if len(sids) > 0 {
			n, err := s.deleteRollupsInBatches(ctx, nil, sids, nil)
			total += n
			if err != nil {
				return total, err
			}
		}
	}

	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].interval != keys[j].interval {
			return keys[i].interval < keys[j].interval
		}
		if keys[i].all != keys[j].all {
			return keys[i].all
		}
		return keys[i].beforeMilli < keys[j].beforeMilli
	})
	for _, k := range keys {
		rid, ok, err := s.lookupResolutionID(ctx, k.interval)
		if err != nil || !ok {
			if err != nil {
				return total, err
			}
			continue
		}
		sids, err := s.lookupSeriesIDsByMetrics(ctx, groups[k])
		if err != nil || len(sids) == 0 {
			if err != nil {
				return total, err
			}
			continue
		}
		var cutoff *int64
		if !k.all {
			b := k.beforeMilli
			cutoff = &b
		}
		n, err := s.deleteRollupsInBatches(ctx, &rid, sids, cutoff)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Store) lookupResolutionID(ctx context.Context, interval time.Duration) (int64, bool, error) {
	var id int64
	err := s.reader().QueryRowContext(ctx,
		fmt.Sprintf("SELECT id FROM %s WHERE resolution_milli = %s", s.tables.resolutions, s.cfg.Driver.placeholder(1)),
		interval.Milliseconds()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

func (s *Store) lookupSeriesIDsByMetrics(ctx context.Context, names []string) ([]int64, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(names))
	inClause := appendPlaceholders(s.cfg.Driver, &args, names)
	rows, err := s.reader().QueryContext(ctx, fmt.Sprintf("SELECT id FROM %s WHERE metric_name IN (%s) ORDER BY id", s.tables.series, inClause), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) deleteRollupsInBatches(ctx context.Context, resID *int64, seriesIDs []int64, beforeMilli *int64) (int64, error) {
	batchSize := s.cleanupBatch
	if batchSize <= 0 {
		batchSize = defaultCleanupDeleteBatchSize
	}
	if len(seriesIDs) == 0 {
		return s.deleteRollupSliceInBatches(ctx, resID, nil, beforeMilli, batchSize)
	}
	var total int64
	for start := 0; start < len(seriesIDs); start += cleanupSeriesChunkSize {
		n, err := s.deleteRollupSliceInBatches(ctx, resID, seriesIDs[start:min(start+cleanupSeriesChunkSize, len(seriesIDs))], beforeMilli, batchSize)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Store) deleteRollupSliceInBatches(ctx context.Context, resID *int64, seriesChunk []int64, beforeMilli *int64, batchSize int) (int64, error) {
	d := s.cfg.Driver
	parts := make([]string, 0, 3)
	args := make([]any, 0, len(seriesChunk)+2)
	if resID != nil {
		args = append(args, *resID)
		parts = append(parts, "resolution_id = "+d.placeholder(len(args)))
	}
	if len(seriesChunk) > 0 {
		parts = append(parts, "series_id IN ("+appendPlaceholders(d, &args, seriesChunk)+")")
	}
	if beforeMilli != nil {
		args = append(args, *beforeMilli)
		parts = append(parts, "bucket_milli < "+d.placeholder(len(args)))
	}
	if len(parts) == 0 {
		return 0, nil
	}
	q := d.deleteRollupsBatchSQL(s.tables.rollups, strings.Join(parts, " AND "), batchSize)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := s.execDeleteBatch(ctx, q, args)
		total += n
		if err != nil || n < int64(batchSize) {
			return total, err
		}
	}
}

func (s *Store) execDeleteBatch(ctx context.Context, q string, args []any) (int64, error) {
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return affected, tx.Commit()
}

func scanDefinition(sc interface{ Scan(...any) error }) (Definition, error) {
	var def Definition
	var typ string
	var rawMeta any
	var created, updated int64
	if err := sc.Scan(&def.Name, &typ, &def.Unit, &def.Description, &def.RetentionDays, &rawMeta, &created, &updated); err != nil {
		return Definition{}, err
	}
	meta, err := decodeMap(rawMeta)
	if err != nil {
		return Definition{}, err
	}
	def.Type, def.Metadata = MetricType(typ), meta
	def.CreatedAt, def.UpdatedAt = fromMillis(created), fromMillis(updated)
	return def, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicate key") || strings.Contains(msg, "constraint failed")
}

// --- Global active store lifecycle & operations ---

var (
	store                *Store
	storeFingerprint     string
	storeConnFingerprint string
	storeMu              sync.RWMutex
	storeInitMu          sync.Mutex
	storeOperations      = semaphore.NewWeighted(storeOperationGateWeight)
	compactOperations    = semaphore.NewWeighted(storeOperationGateWeight)
)

func acquireExclusive(ctx context.Context, g *semaphore.Weighted) error {
	return g.Acquire(ctx, storeOperationGateWeight)
}
func releaseExclusive(g *semaphore.Weighted) { g.Release(storeOperationGateWeight) }

type RetentionSummary struct {
	AllPositive bool
	MaxDays     int
}

func GetRetentionSummary(ctx context.Context) (RetentionSummary, error) {
	s := GetStore()
	if s == nil {
		return RetentionSummary{}, ErrStoreNotInitialized
	}
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return RetentionSummary{}, err
	}
	if len(defs) == 0 {
		return RetentionSummary{}, nil
	}
	summary := RetentionSummary{AllPositive: true}
	for _, d := range defs {
		if d.RetentionDays <= 0 {
			summary.AllPositive = false
		}
		if d.RetentionDays > summary.MaxDays {
			summary.MaxDays = d.RetentionDays
		}
	}
	return summary, nil
}

func EnsureBuiltinMetricDefinitions(ctx context.Context, s *Store) error {
	return createBuiltinDefinitions(ctx, s, defaultBuiltinRetentionDays)
}

func createBuiltinDefinitions(ctx context.Context, s *Store, defaultDays int) error {
	if defaultDays < defaultBuiltinRetentionDays {
		defaultDays = defaultBuiltinRetentionDays
	}
	defs := []Definition{
		{Name: MetricCPU, Type: TypeGauge, Unit: "%", Description: "CPU usage percentage"},
		{Name: MetricGPU, Type: TypeGauge, Unit: "%", Description: "GPU usage percentage"},
		{Name: MetricGPUDeviceUsage, Type: TypeGauge, Unit: "%", Description: "Per-device GPU utilization"},
		{Name: MetricGPUMem, Type: TypeGauge, Unit: "bytes", Description: "GPU memory used"},
		{Name: MetricGPUMemTotal, Type: TypeGauge, Unit: "bytes", Description: "GPU memory total"},
		{Name: MetricGPUTemp, Type: TypeGauge, Unit: "°C", Description: "GPU temperature"},
		{Name: MetricRAM, Type: TypeGauge, Unit: "bytes", Description: "RAM used"},
		{Name: MetricSwap, Type: TypeGauge, Unit: "bytes", Description: "Swap used"},
		{Name: MetricLoad, Type: TypeGauge, Unit: "", Description: "System load average"},
		{Name: MetricDisk, Type: TypeGauge, Unit: "bytes", Description: "Disk used"},
		{Name: MetricNetIn, Type: TypeGauge, Unit: "bytes/s", Description: "Network in rate"},
		{Name: MetricNetOut, Type: TypeGauge, Unit: "bytes/s", Description: "Network out rate"},
		{Name: MetricNetTotalUp, Type: TypeCounter, Unit: "bytes", Description: "Network total upload"},
		{Name: MetricNetTotalDown, Type: TypeCounter, Unit: "bytes", Description: "Network total download"},
		{Name: MetricTrafficUp, Type: TypeGauge, Unit: "bytes", Description: "Traffic upload delta"},
		{Name: MetricTrafficDown, Type: TypeGauge, Unit: "bytes", Description: "Traffic download delta"},
		{Name: MetricProcess, Type: TypeGauge, Unit: "count", Description: "Process count"},
		{Name: MetricConnections, Type: TypeGauge, Unit: "count", Description: "TCP connections"},
		{Name: MetricConnectionsUDP, Type: TypeGauge, Unit: "count", Description: "UDP connections"},
		{Name: MetricPingLatency, Type: TypeGauge, Unit: "ms", Description: "Ping latency"},
		{Name: MetricPingLoss, Type: TypeGauge, Unit: "ratio", Description: "Ping packet loss indicator"},
	}
	for _, def := range defs {
		def.RetentionDays = defaultDays
		existing, err := s.GetMetric(ctx, def.Name)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("failed to get metric %s: %w", def.Name, err)
		}
		if err == nil {
			if existing.RetentionDays == 0 {
				continue
			}
			def.RetentionDays = existing.RetentionDays
		}
		if err := s.UpsertMetric(ctx, def); err != nil {
			return fmt.Errorf("failed to create metric %s: %w", def.Name, err)
		}
	}
	return nil
}

func openStore(ctx context.Context, cfg *MetricStoreConfig, defaultDays int) (*Store, error) {
	sc, err := buildStoreConfig(cfg, true)
	if err != nil {
		return nil, err
	}
	s, err := Open(ctx, sc)
	if err != nil {
		return nil, fmt.Errorf("failed to open metric store: %w", err)
	}
	if err := createBuiltinDefinitions(ctx, s, defaultDays); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("failed to create metric definitions: %w", err)
	}
	return s, nil
}

func openWithoutMigration(ctx context.Context, cfg *MetricStoreConfig) (*Store, error) {
	sc, err := buildStoreConfig(cfg, false)
	if err != nil {
		return nil, err
	}
	return Open(ctx, sc)
}

func OpenStoreForMigration(ctx context.Context, cfg *MetricStoreConfig, legacyRetentionDays int) (*Store, error) {
	return openStore(ctx, cfg, max(legacyRetentionDays, defaultBuiltinRetentionDays))
}

func TestConnection(ctx context.Context, cfg *MetricStoreConfig) error {
	s, err := openWithoutMigration(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Ping(ctx)
}

func InitializeStore() error {
	storeInitMu.Lock()
	defer storeInitMu.Unlock()
	if GetStore() != nil {
		return nil
	}
	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return fmt.Errorf("failed to load metric store config: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := openStore(ctx, cfg, defaultBuiltinRetentionDays)
	if err != nil {
		return err
	}
	activateStore(s, targetFingerprint(cfg), connectionFingerprint(cfg), "initialization")
	clearStoreClosing()
	logger.Infof("metricstore", "Metric store initialized successfully (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
	return nil
}

func RecoverStore(ctx context.Context, cfg *MetricStoreConfig) error {
	storeInitMu.Lock()
	defer storeInitMu.Unlock()
	if err := acquireExclusive(ctx, storeOperations); err != nil {
		return fmt.Errorf("wait for metric store operations before recovery: %w", err)
	}
	defer releaseExclusive(storeOperations)
	if isStoreClosing() {
		return ErrStoreBusy
	}
	recovered := *cfg
	recovered.DSN = strings.TrimSpace(recovered.DSN)
	recovered.Driver = string(ResolveDriverFromConfig(recovered.Driver, recovered.DSN))
	target := targetFingerprint(&recovered)
	needsUpgrade, err := structureUpgradeRequiredForConfig(ctx, &recovered)
	if err != nil {
		return err
	}
	save := func() error {
		if err := config.SetMany(map[string]any{
			MetricDBDriverKey:  recovered.Driver,
			MetricDBDSNKey:     recovered.DSN,
			MigrationTargetKey: target,
		}); err != nil {
			return fmt.Errorf("save recovered metric store config: %w", err)
		}
		return nil
	}
	if needsUpgrade {
		if err := save(); err != nil {
			return err
		}
		logger.Infof("metricstore", "Metric store connection recovered; structure upgrade is required (driver=%s)", recovered.Driver)
		return nil
	}
	s, err := openStore(ctx, &recovered, defaultBuiltinRetentionDays)
	if err != nil {
		return err
	}
	if err := save(); err != nil {
		_ = s.Close()
		return err
	}
	activateStore(s, target, connectionFingerprint(&recovered), "recovery")
	clearStoreClosing()
	logger.Infof("metricstore", "Metric store recovered successfully (driver=%s)", recovered.Driver)
	return nil
}

func activateStore(s *Store, fingerprint, connFP, reason string) {
	storeMu.Lock()
	old := store
	store, storeFingerprint, storeConnFingerprint = s, fingerprint, connFP
	storeMu.Unlock()
	if old != nil {
		if err := old.Close(); err != nil {
			logger.Errorf("metricstore", "Failed to close previous metric store during %s: %v", reason, err)
		}
	}
}

func Reload(ctx context.Context) error {
	if err := acquireExclusive(ctx, storeOperations); err != nil {
		return fmt.Errorf("wait for metric store operations before reload: %w", err)
	}
	defer releaseExclusive(storeOperations)
	if isStoreClosing() {
		return ErrStoreBusy
	}
	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return fmt.Errorf("failed to load metric store config: %w", err)
	}
	nextTarget, nextConn := targetFingerprint(cfg), connectionFingerprint(cfg)
	storeMu.RLock()
	cur, curTarget, curConn := store, storeFingerprint, storeConnFingerprint
	storeMu.RUnlock()

	if cur != nil && curConn != "" && curConn == nextConn && curTarget == nextTarget {
		policy, err := rollupPolicyFromConfig(cfg)
		if err != nil {
			return err
		}
		if err := cur.UpdateRollupPolicy(policy); err != nil {
			return err
		}
		logger.Infof("metricstore", "Metric store rollup policy updated in-place (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
		return nil
	}
	if needsUpgrade, err := structureUpgradeRequiredForConfig(ctx, cfg); err != nil {
		return fmt.Errorf("inspect metric store structure: %w", err)
	} else if needsUpgrade {
		return fmt.Errorf("%w before hot reload", ErrStructureUpgradeRequired)
	}
	if cur != nil && curTarget == nextTarget {
		if err := cur.FlushAllHot(ctx); err != nil {
			logger.Errorf("metricstore", "Failed to flush hot rollups before reload: %v", err)
		}
	}
	s, err := openStore(ctx, cfg, defaultBuiltinRetentionDays)
	if err != nil {
		return err
	}
	activateStore(s, nextTarget, nextConn, "reload")
	logger.Infof("metricstore", "Metric store reloaded successfully (driver=%s)", ResolveDriverFromConfig(cfg.Driver, cfg.DSN))
	return nil
}

func GetStore() *Store {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return store
}

func CloseStoreContext(ctx context.Context) error {
	if err := StopStoreMigrationForShutdown(ctx); err != nil {
		clearStoreClosing()
		return err
	}
	if err := acquireExclusive(ctx, storeOperations); err != nil {
		clearStoreClosing()
		return fmt.Errorf("wait for metric store operations before close: %w", err)
	}
	defer releaseExclusive(storeOperations)
	storeMu.Lock()
	defer storeMu.Unlock()
	var err error
	if store != nil {
		err = store.Close()
		store = nil
	}
	storeFingerprint, storeConnFingerprint = "", ""
	return err
}

func Compact(ctx context.Context, now time.Time) (int, error) {
	if !compactOperations.TryAcquire(storeOperationGateWeight) {
		return 0, ErrCompactInProgress
	}
	defer releaseExclusive(compactOperations)
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return 0, fmt.Errorf("wait for metric store operation before compaction: %w", err)
	}
	defer storeOperations.Release(1)
	storeMu.RLock()
	defer storeMu.RUnlock()
	if store == nil {
		return 0, ErrStoreNotInitialized
	}
	total, err := store.Flush(ctx, now)
	if err != nil {
		return 0, fmt.Errorf("flush closed metric minutes: %w", err)
	}
	coarse, err := store.FlushCoarse(ctx, now)
	if err != nil {
		return total, fmt.Errorf("seal closed metric rollups: %w", err)
	}
	_ = store.ShrinkMemory(ctx)
	return total + coarse, nil
}

func CleanupExpired(ctx context.Context, now time.Time) (int64, error) {
	if err := acquireExclusive(ctx, compactOperations); err != nil {
		return 0, fmt.Errorf("wait for metric compaction before retention cleanup: %w", err)
	}
	defer releaseExclusive(compactOperations)
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return 0, fmt.Errorf("wait for metric store operation before retention cleanup: %w", err)
	}
	defer storeOperations.Release(1)
	storeMu.RLock()
	defer storeMu.RUnlock()
	if store == nil {
		return 0, ErrStoreNotInitialized
	}
	deleted, err := store.CleanupExpired(ctx, now)
	if err != nil {
		return deleted, fmt.Errorf("clean up expired metric data: %w", err)
	}
	_ = store.ShrinkMemory(ctx)
	return deleted, nil
}

func QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, Driver, func(), error) {
	return QueryForDriver(ctx, func(Driver) (string, error) { return query, nil }, args...)
}

func QueryReadOnlyContext(ctx context.Context, query string, args ...any) (*sql.Rows, Driver, func(), error) {
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return nil, "", nil, fmt.Errorf("wait for metric store operations before query: %w", err)
	}
	s := GetStore()
	if s == nil {
		storeOperations.Release(1)
		return nil, "", nil, ErrStoreNotInitialized
	}
	rows, releaseQuery, err := s.QueryReadOnlyContext(ctx, query, args...)
	if err != nil {
		storeOperations.Release(1)
		return nil, "", nil, err
	}
	return rows, s.Driver(), func() {
		releaseQuery()
		storeOperations.Release(1)
	}, nil
}

func QueryForDriver(ctx context.Context, query func(Driver) (string, error), args ...any) (*sql.Rows, Driver, func(), error) {
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return nil, "", nil, fmt.Errorf("wait for metric store operations before query: %w", err)
	}
	s := GetStore()
	if s == nil {
		storeOperations.Release(1)
		return nil, "", nil, ErrStoreNotInitialized
	}
	stmt, err := query(s.Driver())
	if err != nil {
		storeOperations.Release(1)
		return nil, "", nil, err
	}
	rows, err := s.QueryContext(ctx, stmt, args...)
	if err != nil {
		storeOperations.Release(1)
		return nil, "", nil, err
	}
	return rows, s.Driver(), func() { storeOperations.Release(1) }, nil
}

func ExecContext(ctx context.Context, query string, args ...any) (sql.Result, Driver, error) {
	if err := acquireExclusive(ctx, storeOperations); err != nil {
		return nil, "", fmt.Errorf("wait for metric store operations before execution: %w", err)
	}
	defer releaseExclusive(storeOperations)
	s := GetStore()
	if s == nil {
		return nil, "", ErrStoreNotInitialized
	}
	res, err := s.ExecContext(ctx, query, args...)
	return res, s.Driver(), err
}

func farFuture() time.Time { return time.Now().UTC().Add(365 * 24 * time.Hour) }

func DeleteAllRecords(ctx context.Context) error {
	s := GetStore()
	if s == nil {
		return fmt.Errorf("metric store not enabled")
	}
	for _, name := range recordMetricNames {
		if _, err := s.DeleteBefore(ctx, name, farFuture()); err != nil {
			logger.Errorf("metricstore", "Failed to delete metric %s: %v", name, err)
		}
	}
	clearReportTrafficStates()
	return nil
}

func DeleteAllPingRecords(ctx context.Context) error {
	s := GetStore()
	if s == nil {
		return fmt.Errorf("metric store not enabled")
	}
	for _, name := range pingMetricNames {
		if _, err := s.DeleteBefore(ctx, name, farFuture()); err != nil {
			return fmt.Errorf("failed to delete ping records: %w", err)
		}
	}
	return nil
}

func DeletePingRecordsByTask(ctx context.Context, taskIDs []uint) error {
	s := GetStore()
	if s == nil {
		return fmt.Errorf("metric store not enabled")
	}
	for _, id := range taskIDs {
		for _, name := range pingMetricNames {
			if _, err := s.DeleteSeries(ctx, Query{MetricName: name, Tags: map[string]string{"task_id": fmt.Sprintf("%d", id)}}); err != nil {
				return fmt.Errorf("failed to delete ping records for task %d: %w", id, err)
			}
		}
	}
	return nil
}

func DeleteEntity(ctx context.Context, entityID string) error {
	s := GetStore()
	if s == nil {
		return fmt.Errorf("metric store not enabled")
	}
	if _, err := s.DeleteEntity(ctx, entityID); err != nil {
		return fmt.Errorf("failed to delete metric records for entity %s: %w", entityID, err)
	}
	reportTrafficStates.Delete(entityID)
	return nil
}

func DeleteEntityAsync(entityID string) {
	go func() {
		if err := DeleteEntity(context.Background(), entityID); err != nil {
			logger.Errorf("metricstore", "Failed to delete metric records for entity %s: %v", entityID, err)
		}
	}()
}

func DeleteMetricDataAsync(metricName string) {
	go func() {
		s := GetStore()
		if s == nil {
			logger.Errorf("metricstore", "Failed to delete disabled metric %s: metric store not enabled", metricName)
			return
		}
		if _, err := s.DeleteMetricDataIfDisabled(context.Background(), metricName); err != nil {
			logger.Errorf("metricstore", "Failed to delete disabled metric %s: %v", metricName, err)
		}
	}()
}
