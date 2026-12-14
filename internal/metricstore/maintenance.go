package metricstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

type StorageInfo struct {
	Driver Driver
	Action MaintenanceAction
	Size   int64
}

type MaintenanceResult struct {
	Driver          Driver
	Action          MaintenanceAction
	Before          int64
	After           int64
	BeforeSizeError error
	AfterSizeError  error
}

func InspectStorage(ctx context.Context) (StorageInfo, error) {
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return StorageInfo{}, fmt.Errorf("wait for metric store operations before inspection: %w", err)
	}
	defer storeOperations.Release(1)
	s := GetStore()
	if s == nil {
		return StorageInfo{}, ErrStoreNotInitialized
	}
	size, err := s.StorageSize(ctx)
	return StorageInfo{Driver: s.Driver(), Action: s.MaintenanceAction(), Size: size}, err
}

func ReclaimSpace(ctx context.Context) (MaintenanceResult, error) {
	_ = ctx
	if err := acquireExclusive(context.Background(), storeOperations); err != nil {
		return MaintenanceResult{}, err
	}
	defer releaseExclusive(storeOperations)
	s := GetStore()
	if s == nil {
		return MaintenanceResult{}, ErrStoreNotInitialized
	}
	mctx := context.Background()
	res := MaintenanceResult{Driver: s.Driver(), Action: s.MaintenanceAction()}
	res.Before, res.BeforeSizeError = s.StorageSize(mctx)
	err := deleteUndefinedMetrics(mctx, s)
	if err == nil {
		err = s.ReclaimSpace(mctx)
	}
	res.After, res.AfterSizeError = s.StorageSize(mctx)
	return res, err
}

func deleteUndefinedMetrics(ctx context.Context, s *Store) error {
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return fmt.Errorf("list metric definitions before reclaim: %w", err)
	}
	builtin := stringSet(builtinMetricNames)
	for _, def := range defs {
		if _, ok := builtin[def.Name]; !ok {
			if err := s.DeleteMetric(ctx, def.Name); err != nil {
				return fmt.Errorf("delete undefined metric %q before reclaim: %w", def.Name, err)
			}
		}
	}
	return nil
}

func (s *Store) StorageSize(ctx context.Context) (int64, error) {
	return s.storageSizeForTables(ctx, []string{s.tables.definitions, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.rollups})
}

func (s *Store) LegacyStorageSize(ctx context.Context) (int64, error) {
	names := []string{s.tables.definitions, s.tables.points, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.rollups, s.tables.watermarks}
	if s.cfg.Driver == DriverMySQL {
		names = append(names, s.mysqlLegacyBackupTables()...)
	}
	return s.storageSizeForTables(ctx, names)
}

func (s *Store) storageSizeForTables(ctx context.Context, tableNames []string) (int64, error) {
	s.maintenanceMu.RLock()
	defer s.maintenanceMu.RUnlock()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return 0, ErrClosed
	}
	if s.cfg.Driver == DriverSQLite {
		return s.sqliteStorageSize(ctx)
	}
	args := make([]any, 0, len(tableNames))
	var query string
	switch s.cfg.Driver {
	case DriverMySQL:
		in := appendPlaceholders(s.cfg.Driver, &args, tableNames)
		query = "SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH), 0) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN (" + in + ")"
	case DriverPostgreSQL:
		lower := make([]string, len(tableNames))
		for i, n := range tableNames {
			lower[i] = strings.ToLower(n)
		}
		in := appendPlaceholders(s.cfg.Driver, &args, lower)
		query = "SELECT COALESCE(SUM(pg_total_relation_size(c.oid)), 0) FROM pg_catalog.pg_class AS c JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname IN (" + in + ")"
	default:
		return 0, fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, s.cfg.Driver)
	}
	var size int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&size); err != nil {
		return 0, fmt.Errorf("metric: query %s storage size: %w", s.cfg.Driver, err)
	}
	return size, nil
}

func (s *Store) sqliteStorageSize(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return 0, fmt.Errorf("metric: list sqlite databases: %w", err)
	}
	var path string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if name == "main" {
			path = file
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return 0, err
	}
	if path == "" {
		return 0, nil
	}
	// PRAGMA database_list returns the actual file path, not a DSN.
	var size int64
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		switch {
		case err == nil:
			size += info.Size()
		case errors.Is(err, os.ErrNotExist):
		default:
			return 0, fmt.Errorf("metric: stat sqlite storage file %q: %w", name, err)
		}
	}
	return size, nil
}

func sqliteCheckpoint(ctx context.Context, db *sql.DB) error {
	var busy, logFrames, checkpointedFrames int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointedFrames); err != nil {
		return fmt.Errorf("metric: checkpoint sqlite WAL: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("metric: checkpoint sqlite WAL: database is busy (%d log frames, %d checkpointed)", logFrames, checkpointedFrames)
	}
	return nil
}

func (s *Store) ShrinkMemory(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return ErrClosed
	}
	if s.cfg.Driver != DriverSQLite {
		return nil
	}
	_, err := s.db.ExecContext(ctx, "PRAGMA shrink_memory")
	return err
}

func (s *Store) ReclaimSpace(ctx context.Context) error {
	ctx = context.Background()
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return ErrClosed
	}
	if err := s.cleanupOrphanedMetricData(ctx); err != nil {
		return err
	}
	switch s.cfg.Driver {
	case DriverSQLite:
		if err := s.reencodeLegacyDigests(ctx); err != nil {
			return err
		}
		if err := sqliteCheckpoint(ctx, s.db); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
			return fmt.Errorf("metric: vacuum sqlite database: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, "PRAGMA optimize"); err != nil {
			return fmt.Errorf("metric: optimize sqlite database: %w", err)
		}
		if err := sqliteCheckpoint(ctx, s.db); err != nil {
			return err
		}
		_, _ = s.db.ExecContext(ctx, "PRAGMA shrink_memory")
		return nil
	case DriverMySQL:
		names := s.quotedManagedTables(DriverMySQL)
		return s.optimizeMySQLTables(ctx, "OPTIMIZE TABLE "+strings.Join(names, ", "))
	case DriverPostgreSQL:
		names := s.quotedManagedTables(DriverPostgreSQL)
		_, err := s.db.ExecContext(ctx, "VACUUM (FULL, ANALYZE) "+strings.Join(names, ", "))
		return err
	default:
		return fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, s.cfg.Driver)
	}
}

func (s *Store) quotedManagedTables(driver Driver) []string {
	raw := []string{s.tables.definitions, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.rollups}
	out := make([]string, len(raw))
	for i, n := range raw {
		if driver == DriverMySQL {
			out[i] = "`" + strings.ReplaceAll(n, "`", "``") + "`"
		} else {
			out[i] = `"` + strings.ReplaceAll(strings.ToLower(n), `"`, `""`) + `"`
		}
	}
	return out
}

func (s *Store) optimizeMySQLTables(ctx context.Context, query string) error {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("metric: optimize MySQL metric tables: %w", err)
	}
	var errs []error
	for rows.Next() {
		var table, op, msgType, msg string
		if err := rows.Scan(&table, &op, &msgType, &msg); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.EqualFold(strings.TrimSpace(msgType), "error") {
			errs = append(errs, fmt.Errorf("metric: optimize MySQL table %s: %s", strings.TrimSpace(table), strings.TrimSpace(msg)))
		}
	}
	errs = append(errs, rows.Err(), rows.Close())
	return errors.Join(errs...)
}

func (s *Store) cleanupOrphanedMetricData(ctx context.Context) error {
	stmts := []string{
		fmt.Sprintf("DELETE FROM %s WHERE NOT EXISTS (SELECT 1 FROM %s s JOIN %s d ON d.name = s.metric_name WHERE s.id = %s.series_id)",
			s.tables.rollups, s.tables.series, s.tables.definitions, s.tables.rollups),
		fmt.Sprintf("DELETE FROM %s WHERE NOT EXISTS (SELECT 1 FROM %s r WHERE r.series_id = %s.id)", s.tables.series, s.tables.rollups, s.tables.series),
		fmt.Sprintf("DELETE FROM %s WHERE NOT EXISTS (SELECT 1 FROM %s r WHERE r.label_id = %s.id)", s.tables.labels, s.tables.rollups, s.tables.labels),
		fmt.Sprintf("DELETE FROM %s WHERE NOT EXISTS (SELECT 1 FROM %s r WHERE r.resolution_id = %s.id)", s.tables.resolutions, s.tables.rollups, s.tables.resolutions),
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

const (
	digestReencodeKey       = "legacy_tdigest_v1"
	digestReencodeBatchSize = 256
)

func (s *Store) reencodeLegacyDigests(ctx context.Context) error {
	if s.cfg.Driver != DriverSQLite {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		state_key TEXT PRIMARY KEY, phase TEXT NOT NULL, upper_rowid INTEGER NOT NULL,
		cursor_rowid INTEGER NOT NULL, updated_at_milli INTEGER NOT NULL)`, s.tables.state)); err != nil {
		return err
	}
	var phase string
	var upper, cursor int64
	err := s.db.QueryRowContext(ctx, fmt.Sprintf("SELECT phase, upper_rowid, cursor_rowid FROM %s WHERE state_key = ?", s.tables.state), digestReencodeKey).
		Scan(&phase, &upper, &cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if phase == "complete" {
		return nil
	}
	saveState := func(exec sqlExecer, p string, u, c int64) error {
		_, err := exec.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (state_key, phase, upper_rowid, cursor_rowid, updated_at_milli)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT(state_key) DO UPDATE SET phase=excluded.phase,
			upper_rowid=excluded.upper_rowid, cursor_rowid=excluded.cursor_rowid, updated_at_milli=excluded.updated_at_milli`, s.tables.state),
			digestReencodeKey, p, u, c, timeMillis(time.Now()))
		return err
	}
	if phase == "" {
		if err := s.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COALESCE(MAX(rowid), 0) FROM %s", s.tables.rollups)).Scan(&upper); err != nil {
			return err
		}
		phase = "running"
		if err := saveState(s.db, phase, upper, cursor); err != nil {
			return err
		}
	}
	for cursor < upper {
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
			"SELECT rowid, digest FROM %s WHERE rowid > ? AND rowid <= ? AND digest IS NOT NULL AND substr(digest, 1, 2) = ? ORDER BY rowid LIMIT ?",
			s.tables.rollups), cursor, upper, []byte{tdigestMagic0, tdigestMagic1}, digestReencodeBatchSize)
		if err != nil {
			return err
		}
		type item struct {
			rowID  int64
			digest []byte
		}
		var batch []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.rowID, &it.digest); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(batch) == 0 {
			return saveState(s.db, "complete", upper, upper)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, it := range batch {
			d, err := DecodeTDigest(it.digest)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET digest = ? WHERE rowid = ?", s.tables.rollups), encodeStoredTDigest(d), it.rowID); err != nil {
				_ = tx.Rollback()
				return err
			}
			cursor = it.rowID
		}
		if cursor >= upper {
			phase = "complete"
		}
		if err := saveState(tx, phase, upper, cursor); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return saveState(s.db, "complete", upper, cursor)
}
