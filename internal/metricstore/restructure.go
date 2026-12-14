package metricstore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/komari-monitor/komari/internal/config"
)

type RestructureProgress struct {
	Phase         string
	CurrentMetric string
	RowsDone      int64
	RowsTotal     int64
	MetricsDone   int
	MetricsTotal  int
}

type RestructureResult struct {
	BeforeBytes int64
	AfterBytes  int64
	RowsCopied  int64
	Metrics     int
}

func StructureUpgradeRequired(ctx context.Context) (bool, error) {
	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return false, err
	}
	return structureUpgradeRequiredForConfig(ctx, cfg)
}

func structureUpgradeRequiredForConfig(ctx context.Context, cfg *MetricStoreConfig) (bool, error) {
	s, err := openWithoutMigration(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer s.Close()
	return s.NeedsRestructure(ctx)
}

func RestructureConfiguredStore(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	return rebuildConfiguredStore(ctx, report, (*Store).Restructure)
}

func DiscardConfiguredStoreHistory(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	return rebuildConfiguredStore(ctx, report, (*Store).DiscardHistory)
}

func rebuildConfiguredStore(ctx context.Context, report func(RestructureProgress), rebuild func(*Store, context.Context, func(RestructureProgress)) (RestructureResult, error)) (RestructureResult, error) {
	if report == nil {
		report = func(RestructureProgress) {}
	}
	cfg, err := config.GetManyAs[MetricStoreConfig]()
	if err != nil {
		return RestructureResult{}, err
	}
	s, err := openWithoutMigration(ctx, cfg)
	if err != nil {
		return RestructureResult{}, err
	}
	defer s.Close()

	before, err := s.LegacyStorageSize(ctx)
	if err != nil {
		return RestructureResult{}, fmt.Errorf("measure legacy metric storage: %w", err)
	}
	res, err := rebuild(s, ctx, report)
	if err != nil {
		return RestructureResult{}, err
	}
	report(RestructureProgress{Phase: "reclaiming", RowsDone: res.RowsCopied, RowsTotal: res.RowsCopied, MetricsDone: res.Metrics, MetricsTotal: res.Metrics})
	if err := s.ReclaimSpace(ctx); err != nil {
		return RestructureResult{}, fmt.Errorf("reclaim metric storage: %w", err)
	}
	after, err := s.StorageSize(ctx)
	if err != nil {
		return RestructureResult{}, fmt.Errorf("measure rebuilt metric storage: %w", err)
	}
	res.BeforeBytes, res.AfterBytes = before, after
	return res, nil
}

// --- Schema inspection & legacy restructure engine ---

const restructureRollupReadBatch = 5000

type metricSchemaShape struct {
	definitionsExists, definitionsNormalized, definitionsLegacy bool
	pointsExists, pointsLegacy                                  bool
	rollupsExists, rollupsNormalized, rollupsLegacy             bool
	seriesNormalized, labelsNormalized, resolutionsNormalized   bool
	foreignKeysNormalized, watermarksExists, mysqlBackupsExist  bool
}

var (
	normalizedDefCols    = []string{"name", "type", "unit", "description", "retention_days", "metadata", "created_at_milli", "updated_at_milli"}
	legacyDefCols        = []string{"name", "type", "unit", "description", "retention_days", "metadata", "created_at", "updated_at"}
	legacyPointCols      = []string{"id", "metric_name", "entity_id", "tags_hash", "ts_nano", "value", "tags", "labels", "created_at"}
	normalizedSeriesCols = []string{"id", "metric_name", "entity_id", "tags_hash", "tags"}
	normalizedLabelCols  = []string{"id", "labels_hash", "labels"}
	normalizedResCols    = []string{"id", "resolution_milli"}
	normalizedRollupCols = []string{"series_id", "resolution_id", "label_id", "bucket_milli", "count", "sum", "sum_sq", "min_val", "max_val", "first_val", "first_ts_milli", "last_val", "last_ts_milli", "digest", "created_at_milli"}
	legacyRollupCols     = []string{"id", "metric_name", "entity_id", "tags_hash", "tags", "resolution_nano", "bucket_nano", "count", "sum", "sum_sq", "min_val", "max_val", "first_val", "first_ts", "last_val", "last_ts", "digest", "created_at"}
)

func (sh metricSchemaShape) hasAnyTable() bool {
	return sh.definitionsExists || sh.pointsExists || sh.rollupsExists ||
		sh.seriesNormalized || sh.labelsNormalized || sh.resolutionsNormalized ||
		sh.watermarksExists || sh.mysqlBackupsExist
}

func (sh metricSchemaShape) normalizedColumnsComplete() bool {
	return sh.definitionsNormalized && sh.seriesNormalized && sh.labelsNormalized && sh.resolutionsNormalized && sh.rollupsNormalized
}

func (sh metricSchemaShape) normalizedComplete() bool {
	return sh.normalizedColumnsComplete() && sh.foreignKeysNormalized
}

func (sh metricSchemaShape) needsRestructure() bool {
	if sh.normalizedComplete() {
		return sh.pointsExists || sh.watermarksExists || sh.mysqlBackupsExist
	}
	return sh.hasAnyTable()
}

func (s *Store) NeedsRestructure(ctx context.Context) (bool, error) {
	if err := s.ensureOpen(); err != nil {
		return false, err
	}
	sh, err := s.inspectSchema(ctx)
	return sh.needsRestructure(), err
}

func (s *Store) inspectSchema(ctx context.Context) (metricSchemaShape, error) {
	var sh metricSchemaShape
	var err error
	if sh.definitionsExists, err = s.tableExists(ctx, s.tables.definitions); err != nil {
		return sh, err
	}
	if sh.definitionsExists {
		if sh.definitionsNormalized, err = s.columnsExist(ctx, s.tables.definitions, normalizedDefCols); err != nil {
			return sh, err
		}
		if sh.definitionsLegacy, err = s.columnsExist(ctx, s.tables.definitions, legacyDefCols); err != nil {
			return sh, err
		}
	}
	if sh.pointsExists, err = s.tableExists(ctx, s.tables.points); err != nil {
		return sh, err
	}
	if sh.pointsExists {
		if sh.pointsLegacy, err = s.columnsExist(ctx, s.tables.points, legacyPointCols); err != nil {
			return sh, err
		}
	}
	if sh.rollupsExists, err = s.tableExists(ctx, s.tables.rollups); err != nil {
		return sh, err
	}
	if sh.rollupsExists {
		if sh.rollupsNormalized, err = s.columnsExist(ctx, s.tables.rollups, normalizedRollupCols); err != nil {
			return sh, err
		}
		if sh.rollupsLegacy, err = s.columnsExist(ctx, s.tables.rollups, legacyRollupCols); err != nil {
			return sh, err
		}
	}
	if sh.seriesNormalized, err = s.tableColsExist(ctx, s.tables.series, normalizedSeriesCols); err != nil {
		return sh, err
	}
	if sh.labelsNormalized, err = s.tableColsExist(ctx, s.tables.labels, normalizedLabelCols); err != nil {
		return sh, err
	}
	if sh.resolutionsNormalized, err = s.tableColsExist(ctx, s.tables.resolutions, normalizedResCols); err != nil {
		return sh, err
	}
	if sh.normalizedColumnsComplete() {
		if sh.foreignKeysNormalized, err = s.normalizedForeignKeysExist(ctx); err != nil {
			return sh, err
		}
	}
	if sh.watermarksExists, err = s.tableExists(ctx, s.tables.watermarks); err != nil {
		return sh, err
	}
	if s.cfg.Driver == DriverMySQL {
		for _, tbl := range s.mysqlLegacyBackupTables() {
			if ok, err := s.tableExists(ctx, tbl); err != nil {
				return sh, err
			} else if ok {
				sh.mysqlBackupsExist = true
				break
			}
		}
	}
	return sh, nil
}

func (s *Store) mysqlLegacySourceTables() []string {
	return []string{s.tables.points, s.tables.watermarks, s.tables.rollups, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.definitions}
}

func (s *Store) mysqlLegacyBackupTables() []string {
	src := s.mysqlLegacySourceTables()
	out := make([]string, len(src))
	for i, name := range src {
		out[i] = name + "_legacy"
	}
	return out
}

func (s *Store) normalizedForeignKeysExist(ctx context.Context) (bool, error) {
	fks := []struct{ tbl, col, refTbl, refCol string }{
		{s.tables.series, "metric_name", s.tables.definitions, "name"},
		{s.tables.rollups, "series_id", s.tables.series, "id"},
		{s.tables.rollups, "resolution_id", s.tables.resolutions, "id"},
		{s.tables.rollups, "label_id", s.tables.labels, "id"},
	}
	for _, fk := range fks {
		var found bool
		switch s.cfg.Driver {
		case DriverSQLite:
			rows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_list("+fk.tbl+")")
			if err != nil {
				return false, err
			}
			for rows.Next() {
				var id, seq int
				var refTbl, col, refCol, onUpd, onDel, match string
				if err := rows.Scan(&id, &seq, &refTbl, &col, &refCol, &onUpd, &onDel, &match); err != nil {
					_ = rows.Close()
					return false, err
				}
				if col == fk.col && refTbl == fk.refTbl && refCol == fk.refCol && strings.EqualFold(onDel, "CASCADE") {
					found = true
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return false, err
			}
			_ = rows.Close()
		case DriverMySQL:
			var n int
			err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.KEY_COLUMN_USAGE kcu
				JOIN information_schema.REFERENTIAL_CONSTRAINTS rc ON kcu.CONSTRAINT_SCHEMA = rc.CONSTRAINT_SCHEMA AND kcu.CONSTRAINT_NAME = rc.CONSTRAINT_NAME
				WHERE kcu.CONSTRAINT_SCHEMA = DATABASE() AND kcu.TABLE_NAME = ? AND kcu.COLUMN_NAME = ?
				  AND kcu.REFERENCED_TABLE_NAME = ? AND kcu.REFERENCED_COLUMN_NAME = ? AND rc.DELETE_RULE = 'CASCADE'`,
				fk.tbl, fk.col, fk.refTbl, fk.refCol).Scan(&n)
			if err != nil {
				return false, err
			}
			found = n > 0
		case DriverPostgreSQL:
			var n int
			err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.table_constraints tc
				JOIN information_schema.key_column_usage kcu ON tc.constraint_schema = kcu.constraint_schema AND tc.constraint_name = kcu.constraint_name
				JOIN information_schema.constraint_column_usage ccu ON tc.constraint_schema = ccu.constraint_schema AND tc.constraint_name = ccu.constraint_name
				WHERE tc.table_schema = current_schema() AND tc.constraint_type = 'FOREIGN KEY'
				  AND tc.table_name = $1 AND kcu.column_name = $2 AND ccu.table_name = $3 AND ccu.column_name = $4
				  AND tc.constraint_name IN (SELECT rc.constraint_name FROM information_schema.referential_constraints rc WHERE rc.constraint_schema = current_schema() AND rc.delete_rule = 'CASCADE')`,
				strings.ToLower(fk.tbl), fk.col, strings.ToLower(fk.refTbl), fk.refCol).Scan(&n)
			if err != nil {
				return false, err
			}
			found = n > 0
		default:
			return false, fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, s.cfg.Driver)
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

func (s *Store) openShadowStore(ctx context.Context, defs []Definition) (*Store, error) {
	if s.cfg.Driver == DriverMySQL && len(s.cfg.TablePrefix) > 27 {
		return nil, fmt.Errorf("%w: table prefix is too long for MySQL rebuild identifiers", ErrInvalidArgument)
	}
	if s.cfg.Driver == DriverPostgreSQL && len(s.cfg.TablePrefix) > 26 {
		return nil, fmt.Errorf("%w: table prefix is too long for PostgreSQL rebuild identifiers", ErrInvalidArgument)
	}
	cfg := s.cfg
	cfg.DB = s.db
	cfg.AutoMigrate = false
	cfg.TablePrefix = s.cfg.TablePrefix + "rebuild_"
	shadow, err := Open(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create rebuild schema: %w", err)
	}
	for _, tbl := range []string{shadow.tables.points, shadow.tables.watermarks, shadow.tables.rollups, shadow.tables.series, shadow.tables.labels, shadow.tables.resolutions, shadow.tables.definitions, shadow.tables.state} {
		if _, err := shadow.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+tbl); err != nil {
			_ = shadow.Close()
			return nil, err
		}
	}
	if err := shadow.Migrate(ctx); err != nil {
		_ = shadow.Close()
		return nil, err
	}
	for _, def := range defs {
		if err := shadow.UpsertMetric(ctx, def); err != nil {
			_ = shadow.Close()
			return nil, err
		}
	}
	return shadow, nil
}

func (s *Store) Restructure(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	defer s.invalidateDefCache()
	if err := s.ensureOpen(); err != nil {
		return RestructureResult{}, err
	}
	sh, err := s.inspectSchema(ctx)
	if err != nil || !sh.needsRestructure() {
		return RestructureResult{}, err
	}
	if sh.normalizedComplete() {
		return s.removeObsoleteRawTables(ctx, report, sh)
	}
	if sh.normalizedColumnsComplete() {
		return s.rebuildNormalizedSchema(ctx, report)
	}
	if (!sh.definitionsNormalized && !sh.definitionsLegacy) || (sh.pointsExists && !sh.pointsLegacy) || (sh.rollupsExists && !sh.rollupsLegacy) {
		return RestructureResult{}, fmt.Errorf("metric schema is incomplete or unrecognized; history cannot be preserved safely")
	}

	defs, err := s.readDefinitionsForShape(ctx, sh)
	if err != nil {
		return RestructureResult{}, err
	}
	rowsTotal, err := s.countTables(ctx, s.tables.points, s.tables.rollups)
	if err != nil {
		return RestructureResult{}, err
	}
	remaining, err := s.legacyMetricRowCounts(ctx, defs)
	if err != nil {
		return RestructureResult{}, err
	}

	shadow, err := s.openShadowStore(ctx, defs)
	if err != nil {
		return RestructureResult{}, err
	}
	defer shadow.Close()

	prog := RestructureProgress{Phase: "copying", RowsTotal: rowsTotal, MetricsTotal: len(defs)}
	for _, c := range remaining {
		if c == 0 {
			prog.MetricsDone++
		}
	}
	emit := func() {
		if report != nil {
			report(prog)
		}
	}
	emit()

	ptsCopied, err := s.copyLegacyPoints(ctx, shadow, defs, remaining, &prog, report)
	if err != nil {
		return RestructureResult{}, err
	}
	rollCopied, err := s.copyLegacyRollups(ctx, shadow, remaining, &prog, report)
	if err != nil {
		return RestructureResult{}, err
	}
	rowsCopied := ptsCopied + rollCopied
	if err := shadow.flushAllHotRollups(ctx); err != nil {
		return RestructureResult{}, err
	}
	now := time.Now().UTC()
	if _, err := shadow.Flush(ctx, now); err != nil {
		return RestructureResult{}, err
	}
	if _, err := shadow.FlushCoarse(ctx, now); err != nil {
		return RestructureResult{}, err
	}
	if shadow.hasRollupTier(time.Hour) {
		if err := shadow.RebuildCoarserRollups(ctx, time.Hour); err != nil {
			return RestructureResult{}, err
		}
	}
	if _, err := shadow.CleanupExpired(ctx, now); err != nil {
		return RestructureResult{}, err
	}
	if err := shadow.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, fmt.Errorf("validate rebuild schema before switch: %w", err)
	}

	prog.Phase = "switching"
	emit()
	if err := s.replaceLegacyTables(ctx, shadow); err != nil {
		return RestructureResult{}, err
	}
	if err := s.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, fmt.Errorf("validate rebuilt schema after switch: %w", err)
	}
	prog.Phase, prog.RowsDone, prog.MetricsDone = "completed", prog.RowsTotal, prog.MetricsTotal
	emit()
	return RestructureResult{RowsCopied: rowsCopied, Metrics: len(defs)}, nil
}

func (s *Store) rebuildNormalizedSchema(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return RestructureResult{}, err
	}
	if err := s.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, fmt.Errorf("validate normalized data before rebuilding relationships: %w", err)
	}
	rowsTotal, err := s.countTables(ctx, s.tables.rollups)
	if err != nil {
		return RestructureResult{}, err
	}
	shadow, err := s.openShadowStore(ctx, defs)
	if err != nil {
		return RestructureResult{}, err
	}
	defer shadow.Close()

	prog := RestructureProgress{Phase: "copying", RowsTotal: rowsTotal, MetricsTotal: len(defs)}
	emit := func() {
		if report != nil {
			report(prog)
		}
	}
	emit()
	copied, err := s.copyNormalizedRollups(ctx, shadow, defs, &prog, report)
	if err != nil {
		return RestructureResult{}, err
	}
	if err := shadow.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, fmt.Errorf("validate relationship rebuild before switch: %w", err)
	}
	prog.Phase = "switching"
	emit()
	if err := s.replaceLegacyTables(ctx, shadow); err != nil {
		return RestructureResult{}, err
	}
	if err := s.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, fmt.Errorf("validate relationship rebuild after switch: %w", err)
	}
	prog.Phase, prog.RowsDone, prog.MetricsDone = "completed", prog.RowsTotal, prog.MetricsTotal
	emit()
	return RestructureResult{RowsCopied: copied, Metrics: len(defs)}, nil
}

func (s *Store) DiscardHistory(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	defer s.invalidateDefCache()
	if err := s.ensureOpen(); err != nil {
		return RestructureResult{}, err
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	sh, err := s.inspectSchema(ctx)
	if err != nil {
		return RestructureResult{}, err
	}
	if sh.normalizedComplete() {
		return s.discardNormalizedHistory(ctx, report)
	}
	if !sh.hasAnyTable() {
		return RestructureResult{}, nil
	}
	defs, err := s.readDefinitionsForShape(ctx, sh)
	if err != nil {
		return RestructureResult{}, fmt.Errorf("preserve metric definitions before discarding history: %w", err)
	}
	rowsTotal, err := s.countTables(ctx, s.tables.points, s.tables.rollups)
	if err != nil {
		return RestructureResult{}, err
	}
	emit := func(p RestructureProgress) {
		if report != nil {
			report(p)
		}
	}
	emit(RestructureProgress{Phase: "discarding", RowsTotal: rowsTotal, MetricsTotal: len(defs)})

	shadow, err := s.openShadowStore(ctx, defs)
	if err != nil {
		return RestructureResult{}, err
	}
	defer shadow.Close()
	if err := shadow.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, err
	}
	emit(RestructureProgress{Phase: "discarding", RowsDone: rowsTotal, RowsTotal: rowsTotal, MetricsDone: len(defs), MetricsTotal: len(defs)})
	emit(RestructureProgress{Phase: "switching", RowsDone: rowsTotal, RowsTotal: rowsTotal, MetricsDone: len(defs), MetricsTotal: len(defs)})
	if err := s.replaceLegacyTables(ctx, shadow); err != nil {
		return RestructureResult{}, err
	}
	if err := s.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, err
	}
	emit(RestructureProgress{Phase: "completed", RowsDone: rowsTotal, RowsTotal: rowsTotal, MetricsDone: len(defs), MetricsTotal: len(defs)})
	return RestructureResult{RowsCopied: rowsTotal, Metrics: len(defs)}, nil
}

func (s *Store) discardNormalizedHistory(ctx context.Context, report func(RestructureProgress)) (RestructureResult, error) {
	s.rollupViewMu.Lock()
	defer s.rollupViewMu.Unlock()
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return RestructureResult{}, err
	}
	rowsTotal, err := s.countTables(ctx, s.tables.rollups, s.tables.points)
	if err != nil {
		return RestructureResult{}, err
	}
	if report != nil {
		report(RestructureProgress{Phase: "discarding", RowsTotal: rowsTotal, MetricsTotal: len(defs)})
	}
	var deleteTables []string
	for _, tbl := range []string{s.tables.points, s.tables.watermarks, s.tables.rollups, s.tables.series, s.tables.labels, s.tables.resolutions} {
		if ok, err := s.tableExists(ctx, tbl); err != nil {
			return RestructureResult{}, err
		} else if ok {
			deleteTables = append(deleteTables, tbl)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RestructureResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, tbl := range deleteTables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return RestructureResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return RestructureResult{}, err
	}
	obsolete := []string{s.tables.points, s.tables.watermarks}
	if s.cfg.Driver == DriverMySQL {
		obsolete = append(obsolete, s.mysqlLegacyBackupTables()...)
	}
	var dropErr error
	for _, tbl := range obsolete {
		if ok, err := s.tableExists(ctx, tbl); err != nil {
			dropErr = err
			break
		} else if ok {
			if _, err := s.db.ExecContext(ctx, "DROP TABLE "+tbl); err != nil {
				dropErr = err
				break
			}
		}
	}
	s.rawMu.Lock()
	clear(s.raw)
	s.rawMu.Unlock()
	s.hotMu.Lock()
	clear(s.hot)
	clear(s.hotReplace)
	s.hotMu.Unlock()
	s.resetSealedCursors()

	if err := s.validateNormalized(ctx, len(defs)); err != nil {
		return RestructureResult{}, err
	}
	if dropErr != nil {
		return RestructureResult{}, fmt.Errorf("drop obsolete metric tables: %w", dropErr)
	}
	if report != nil {
		report(RestructureProgress{Phase: "discarding", RowsDone: rowsTotal, RowsTotal: rowsTotal, MetricsDone: len(defs), MetricsTotal: len(defs)})
		report(RestructureProgress{Phase: "completed", RowsDone: rowsTotal, RowsTotal: rowsTotal, MetricsDone: len(defs), MetricsTotal: len(defs)})
	}
	return RestructureResult{RowsCopied: rowsTotal, Metrics: len(defs)}, nil
}

func (s *Store) removeObsoleteRawTables(ctx context.Context, report func(RestructureProgress), sh metricSchemaShape) (RestructureResult, error) {
	rows, err := s.countTables(ctx, s.tables.points)
	if err != nil {
		return RestructureResult{}, err
	}
	var defs int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.definitions).Scan(&defs); err != nil {
		return RestructureResult{}, err
	}
	if err := s.validateNormalized(ctx, defs); err != nil {
		return RestructureResult{}, err
	}
	prog := RestructureProgress{Phase: "switching", RowsTotal: rows, MetricsTotal: defs}
	if report != nil {
		report(prog)
	}
	if sh.pointsExists {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+s.tables.points); err != nil {
			return RestructureResult{}, err
		}
	}
	if sh.watermarksExists {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+s.tables.watermarks); err != nil {
			return RestructureResult{}, err
		}
	}
	if sh.mysqlBackupsExist {
		if err := s.finishInterruptedMySQLIndexes(ctx); err != nil {
			return RestructureResult{}, err
		}
		for _, tbl := range s.mysqlLegacyBackupTables() {
			if _, err := s.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+tbl); err != nil {
				return RestructureResult{}, err
			}
		}
	}
	if err := s.validateNormalized(ctx, defs); err != nil {
		return RestructureResult{}, err
	}
	prog.Phase, prog.RowsDone, prog.MetricsDone = "completed", rows, defs
	if report != nil {
		report(prog)
	}
	return RestructureResult{Metrics: defs}, nil
}

func (s *Store) validateNormalized(ctx context.Context, expectedDefs int) error {
	for _, tbl := range []string{s.tables.definitions, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.rollups} {
		if ok, err := s.tableExists(ctx, tbl); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("required table %s is missing", tbl)
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.definitions).Scan(&count); err != nil {
		return err
	}
	if count != expectedDefs {
		return fmt.Errorf("definition count = %d, want %d", count, expectedDefs)
	}
	checks := []struct {
		sql, msg string
	}{
		{fmt.Sprintf("SELECT COUNT(*) FROM %s s LEFT JOIN %s d ON d.name = s.metric_name WHERE d.name IS NULL", s.tables.series, s.tables.definitions), "missing metric definition references"},
		{fmt.Sprintf("SELECT COUNT(*) FROM %s r LEFT JOIN %s s ON s.id = r.series_id LEFT JOIN %s d ON d.id = r.resolution_id LEFT JOIN %s l ON l.id = r.label_id WHERE s.id IS NULL OR d.id IS NULL OR l.id IS NULL", s.tables.rollups, s.tables.series, s.tables.resolutions, s.tables.labels), "missing dictionary references"},
		{fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE count <= 0 OR min_val > max_val OR (min_val = max_val AND digest IS NOT NULL) OR (min_val <> max_val AND digest IS NULL)", s.tables.rollups), "invalid aggregate rows"},
	}
	for _, c := range checks {
		var invalid int64
		if err := s.db.QueryRowContext(ctx, c.sql).Scan(&invalid); err != nil {
			return err
		}
		if invalid != 0 {
			return fmt.Errorf("rollups contain %d %s", invalid, c.msg)
		}
	}
	rows, err := s.db.QueryContext(ctx, "SELECT digest FROM "+s.tables.rollups+" WHERE digest IS NOT NULL")
	if err != nil {
		return err
	}
	wantComp := s.rollupPolicy().compression()
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			_ = rows.Close()
			return err
		}
		d, err := DecodeTDigest(blob)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if d.compression != wantComp {
			_ = rows.Close()
			return fmt.Errorf("rollup t-digest compression = %v, want %v", d.compression, wantComp)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var badRes int64
	tiers := s.rollupPolicy().Tiers
	if len(tiers) == 0 {
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+s.tables.rollups).Scan(&badRes); err != nil {
			return err
		}
	} else {
		args := make([]any, 0, len(tiers))
		placeholders := make([]string, len(tiers))
		for i, tier := range tiers {
			placeholders[i] = s.cfg.Driver.placeholder(i + 1)
			args = append(args, tier.Interval.Milliseconds())
		}
		if err := s.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s r
			JOIN %s d ON d.id = r.resolution_id
			WHERE d.resolution_milli NOT IN (%s)`, s.tables.rollups, s.tables.resolutions, strings.Join(placeholders, ", ")), args...).Scan(&badRes); err != nil {
			return err
		}
	}
	if badRes != 0 {
		return fmt.Errorf("rollups contain %d unsupported resolutions", badRes)
	}
	if s.cfg.Driver == DriverSQLite {
		var res string
		if err := s.db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&res); err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(res), "ok") {
			return fmt.Errorf("sqlite quick_check: %s", res)
		}
	}
	return nil
}

func (s *Store) readDefinitionsForShape(ctx context.Context, sh metricSchemaShape) ([]Definition, error) {
	if sh.definitionsNormalized {
		return s.ListMetrics(ctx)
	}
	if !sh.definitionsLegacy {
		return nil, fmt.Errorf("metric definitions table has an unsupported layout")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT name, type, unit, description, retention_days, metadata, created_at, updated_at FROM "+s.tables.definitions+" ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var defs []Definition
	for rows.Next() {
		var d Definition
		var typ string
		var meta any
		var created, updated int64
		if err := rows.Scan(&d.Name, &typ, &d.Unit, &d.Description, &d.RetentionDays, &meta, &created, &updated); err != nil {
			return nil, err
		}
		if d.Metadata, err = decodeMap(meta); err != nil {
			return nil, err
		}
		d.Type, d.CreatedAt, d.UpdatedAt = MetricType(typ), time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
		defs = append(defs, d)
	}
	return defs, rows.Err()
}

func (s *Store) countTables(ctx context.Context, tbls ...string) (int64, error) {
	var total int64
	for _, tbl := range tbls {
		if ok, err := s.tableExists(ctx, tbl); err != nil || !ok {
			if err != nil {
				return 0, err
			}
			continue
		}
		var n int64
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func (s *Store) legacyMetricRowCounts(ctx context.Context, defs []Definition) (map[string]int64, error) {
	counts := make(map[string]int64, len(defs))
	for _, d := range defs {
		counts[d.Name] = 0
	}
	for _, tbl := range []string{s.tables.points, s.tables.rollups} {
		if ok, err := s.tableExists(ctx, tbl); err != nil || !ok {
			if err != nil {
				return nil, err
			}
			continue
		}
		rows, err := s.db.QueryContext(ctx, "SELECT metric_name, COUNT(*) FROM "+tbl+" GROUP BY metric_name")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			var c int64
			if err := rows.Scan(&name, &c); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if _, ok := counts[name]; ok {
				counts[name] += c
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return counts, nil
}

func advanceRestructureMetric(prog *RestructureProgress, rem map[string]int64, name string) {
	if c, ok := rem[name]; ok && c > 0 {
		c--
		rem[name] = c
		if c == 0 {
			prog.MetricsDone++
		}
	}
}

func (s *Store) copyNormalizedRollups(ctx context.Context, shadow *Store, defs []Definition, prog *RestructureProgress, report func(RestructureProgress)) (int64, error) {
	const batchSize = 500
	d := s.cfg.Driver
	q := fmt.Sprintf(`SELECT
		s.entity_id, s.tags, l.labels, d.resolution_milli, r.bucket_milli,
		r.count, r.sum, r.sum_sq, r.min_val, r.max_val,
		r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli,
		r.digest, r.created_at_milli
		FROM %s r
		JOIN %s s ON s.id = r.series_id
		JOIN %s d ON d.id = r.resolution_id
		JOIN %s l ON l.id = r.label_id
		WHERE s.metric_name = %s
		ORDER BY r.series_id, r.resolution_id, r.label_id, r.bucket_milli
		LIMIT %s OFFSET %s`,
		s.tables.rollups, s.tables.series, s.tables.resolutions, s.tables.labels,
		d.placeholder(1), d.placeholder(2), d.placeholder(3))

	var copied int64
	for _, def := range defs {
		var offset int64
		for {
			rows, err := s.db.QueryContext(ctx, q, def.Name, batchSize, offset)
			if err != nil {
				return copied, err
			}
			batch := make([]PersistedRollup, 0, batchSize)
			for rows.Next() {
				var row PersistedRollup
				var rawTags, rawLabels any
				var resMS, bucketMS, firstMS, lastMS, createdMS int64
				if err := rows.Scan(&row.EntityID, &rawTags, &rawLabels, &resMS, &bucketMS,
					&row.Count, &row.Sum, &row.SumSq, &row.Min, &row.Max,
					&row.FirstValue, &firstMS, &row.LastValue, &lastMS, &row.Digest, &createdMS); err != nil {
					_ = rows.Close()
					return copied, err
				}
				row.MetricName = def.Name
				row.Resolution = time.Duration(resMS) * time.Millisecond
				row.Bucket, row.FirstTime, row.LastTime, row.CreatedAt = fromMillis(bucketMS), fromMillis(firstMS), fromMillis(lastMS), fromMillis(createdMS)
				if row.Tags, err = decodeMap(rawTags); err != nil {
					_ = rows.Close()
					return copied, err
				}
				if row.Labels, err = decodeMap(rawLabels); err != nil {
					_ = rows.Close()
					return copied, err
				}
				row.Digest = append([]byte(nil), row.Digest...)
				batch = append(batch, row)
			}
			rowsErr := rows.Err()
			closeErr := rows.Close()
			if rowsErr != nil {
				return copied, rowsErr
			}
			if closeErr != nil {
				return copied, closeErr
			}
			if len(batch) == 0 {
				break
			}
			if err := shadow.ImportRollups(ctx, batch); err != nil {
				return copied, err
			}
			n := int64(len(batch))
			copied += n
			offset += n
			prog.RowsDone += n
			prog.CurrentMetric = def.Name
			if report != nil {
				report(*prog)
			}
			if len(batch) < batchSize {
				break
			}
		}
		prog.MetricsDone++
		if report != nil {
			report(*prog)
		}
	}
	return copied, nil
}

func (s *Store) copyLegacyPoints(ctx context.Context, shadow *Store, defs []Definition, rem map[string]int64, prog *RestructureProgress, report func(RestructureProgress)) (int64, error) {
	if ok, err := s.tableExists(ctx, s.tables.points); err != nil || !ok {
		return 0, err
	}
	known := make(map[string]struct{}, len(defs))
	for _, d := range defs {
		known[d.Name] = struct{}{}
	}
	d := s.cfg.Driver
	var after, copied int64
	for {
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf("SELECT id, metric_name, entity_id, ts_nano, value, tags, labels FROM %s WHERE id > %s ORDER BY id ASC LIMIT %s",
			s.tables.points, d.placeholder(1), d.placeholder(2)), after, 1000)
		if err != nil {
			return copied, err
		}
		var pts []Point
		var scanned int64
		for rows.Next() {
			var id, ts int64
			var name, eid string
			var val float64
			var tags, labels any
			if err := rows.Scan(&id, &name, &eid, &ts, &val, &tags, &labels); err != nil {
				_ = rows.Close()
				return copied, err
			}
			after, scanned = id, scanned+1
			advanceRestructureMetric(prog, rem, name)
			if _, ok := known[name]; !ok {
				continue
			}
			tm, err := decodeMap(tags)
			if err != nil {
				_ = rows.Close()
				return copied, err
			}
			lm, err := decodeMap(labels)
			if err != nil {
				_ = rows.Close()
				return copied, err
			}
			pts = append(pts, Point{MetricName: name, EntityID: eid, Timestamp: time.Unix(0, ts).UTC(), Value: val, Tags: tm, Labels: lm})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return copied, err
		}
		_ = rows.Close()
		if scanned == 0 {
			break
		}
		if len(pts) > 0 {
			if err := shadow.WriteBatch(ctx, pts); err != nil {
				return copied, err
			}
			copied += int64(len(pts))
			prog.CurrentMetric = pts[len(pts)-1].MetricName
		}
		prog.RowsDone += scanned
		if report != nil {
			report(*prog)
		}
		if scanned < 1000 {
			break
		}
	}
	return copied, nil
}

func (s *Store) copyLegacyRollups(ctx context.Context, shadow *Store, rem map[string]int64, prog *RestructureProgress, report func(RestructureProgress)) (int64, error) {
	if ok, err := s.tableExists(ctx, s.tables.rollups); err != nil || !ok {
		return 0, err
	}
	d := s.cfg.Driver
	cache := newRollupDictCache()
	comp := shadow.rollupPolicy().compression()
	var after, copied int64
	for {
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT id, metric_name, entity_id, tags_hash, tags, resolution_nano, bucket_nano,
			count, sum, sum_sq, min_val, max_val, first_val, first_ts, last_val, last_ts, digest FROM %s WHERE id > %s ORDER BY id ASC LIMIT %s`,
			s.tables.rollups, d.placeholder(1), d.placeholder(2)), after, restructureRollupReadBatch)
		if err != nil {
			return copied, err
		}
		type grp struct {
			name     string
			interval time.Duration
			buckets  map[rollupKey]*rollupBucket
		}
		groups := make(map[string]*grp)
		var scanned int64
		for rows.Next() {
			var id, res, bucket, count, firstTS, lastTS int64
			var name, eid, tagsHash string
			var tags any
			var sum, sumSq, minV, maxV, firstV, lastV float64
			var digest []byte
			if err := rows.Scan(&id, &name, &eid, &tagsHash, &tags, &res, &bucket, &count, &sum, &sumSq, &minV, &maxV, &firstV, &firstTS, &lastV, &lastTS, &digest); err != nil {
				_ = rows.Close()
				return copied, err
			}
			after, scanned = id, scanned+1
			advanceRestructureMetric(prog, rem, name)
			if _, ok := rem[name]; !ok {
				continue
			}
			tj, err := rawJSONToString(tags)
			if err != nil {
				_ = rows.Close()
				return copied, err
			}
			dig, err := digestFromRollupLazy(count, minV, maxV, digest)
			if err != nil {
				_ = rows.Close()
				return copied, err
			}
			var compDig *TDigest
			if dig != nil {
				compDig = NewTDigest(comp)
				compDig.Merge(dig)
				compDig.compact()
			}
			k := rollupKey{eid, tagsHash, emptyTagsHash, bucket / int64(time.Millisecond)}
			gk := name + "\x00" + fmt.Sprint(res)
			g := groups[gk]
			if g == nil {
				g = &grp{name: name, interval: time.Duration(res), buckets: make(map[rollupKey]*rollupBucket)}
				groups[gk] = g
			}
			g.buckets[k] = &rollupBucket{
				count: count, sum: sum, sumSq: sumSq, min: minV, max: maxV,
				firstVal: firstV, firstTS: firstTS / int64(time.Millisecond), lastVal: lastV, lastTS: lastTS / int64(time.Millisecond),
				digest: compDig, tagsHash: tagsHash, tagsJSON: tj, labelsHash: emptyTagsHash, labelsJSON: emptyTagsJSON,
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return copied, err
		}
		_ = rows.Close()
		if scanned == 0 {
			break
		}
		if len(groups) > 0 {
			tx, err := shadow.db.BeginTx(ctx, nil)
			if err != nil {
				return copied, err
			}
			gkeys := make([]string, 0, len(groups))
			for k := range groups {
				gkeys = append(gkeys, k)
			}
			sort.Strings(gkeys)
			for _, gk := range gkeys {
				g := groups[gk]
				n, err := shadow.upsertBucketsTx(ctx, g.name, g.interval, g.buckets, false, cache, tx)
				if err != nil {
					_ = tx.Rollback()
					return copied, err
				}
				copied += int64(n)
				prog.CurrentMetric = g.name
			}
			if err := tx.Commit(); err != nil {
				return copied, err
			}
		}
		prog.RowsDone += scanned
		if report != nil {
			report(*prog)
		}
		if scanned < restructureRollupReadBatch {
			break
		}
	}
	return copied, nil
}

func (s *Store) replaceLegacyTables(ctx context.Context, shadow *Store) error {
	if s.cfg.Driver == DriverMySQL {
		return s.replaceLegacyMySQLTables(ctx, shadow)
	}
	if err := shadow.dropNormalizedIndexes(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, tbl := range []string{s.tables.points, s.tables.watermarks, s.tables.rollups, s.tables.series, s.tables.labels, s.tables.resolutions, s.tables.definitions, s.tables.state} {
		if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+tbl); err != nil {
			return err
		}
	}
	for _, p := range [][2]string{
		{shadow.tables.definitions, s.tables.definitions}, {shadow.tables.series, s.tables.series},
		{shadow.tables.labels, s.tables.labels}, {shadow.tables.resolutions, s.tables.resolutions},
		{shadow.tables.rollups, s.tables.rollups}, {shadow.tables.state, s.tables.state},
	} {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE "+p[0]+" RENAME TO "+p[1]); err != nil {
			return err
		}
	}
	if err := s.createPortableNormalizedIndexes(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) replaceLegacyMySQLTables(ctx context.Context, shadow *Store) error {
	backups, sources := s.mysqlLegacyBackupTables(), s.mysqlLegacySourceTables()
	var legacy [][2]string
	for i, src := range sources {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+backups[i]); err != nil {
			return err
		}
		if ok, err := s.tableExists(ctx, src); err != nil {
			return err
		} else if ok {
			legacy = append(legacy, [2]string{src, backups[i]})
		}
	}
	if _, err := s.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+s.tables.state); err != nil {
		return err
	}
	pairs := append(legacy, [][2]string{
		{shadow.tables.definitions, s.tables.definitions}, {shadow.tables.series, s.tables.series},
		{shadow.tables.labels, s.tables.labels}, {shadow.tables.resolutions, s.tables.resolutions},
		{shadow.tables.rollups, s.tables.rollups}, {shadow.tables.state, s.tables.state},
	}...)
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p[0] + " TO " + p[1]
	}
	if _, err := s.db.ExecContext(ctx, "RENAME TABLE "+strings.Join(parts, ", ")); err != nil {
		return err
	}
	if err := s.finishInterruptedMySQLIndexes(ctx); err != nil {
		return err
	}
	for _, p := range legacy {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+p[1]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) finishInterruptedMySQLIndexes(ctx context.Context) error {
	cur := s.normalizedIndexes()
	reb := normalizedIndexesFor(s.cfg.TablePrefix+"rebuild_", s.tables)
	for i := range cur {
		if cur[i].name == reb[i].name {
			continue
		}
		exists, err := s.mysqlIndexExists(ctx, cur[i].table, reb[i].name)
		if err != nil || !exists {
			if err != nil {
				return err
			}
			continue
		}
		canon, err := s.mysqlIndexExists(ctx, cur[i].table, cur[i].name)
		if err != nil {
			return err
		}
		if canon {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", cur[i].table, reb[i].name)); err != nil {
				return err
			}
		} else if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME INDEX %s TO %s", cur[i].table, reb[i].name, cur[i].name)); err != nil {
			return err
		}
	}
	return s.createNormalizedIndexes(ctx)
}

func (s *Store) tableExists(ctx context.Context, name string) (bool, error) {
	_, err := s.db.ExecContext(ctx, "SELECT 1 FROM "+name+" WHERE 1 = 0")
	if err == nil {
		return true, nil
	}
	t := strings.ToLower(err.Error())
	if strings.Contains(t, "no such table") || strings.Contains(t, "doesn't exist") ||
		(strings.Contains(t, "relation ") && strings.Contains(t, "does not exist")) || strings.Contains(t, "sqlstate 42p01") {
		return false, nil
	}
	return false, err
}

func (s *Store) tableColsExist(ctx context.Context, table string, cols []string) (bool, error) {
	ok, err := s.tableExists(ctx, table)
	if err != nil || !ok {
		return false, err
	}
	return s.columnsExist(ctx, table, cols)
}

func (s *Store) columnsExist(ctx context.Context, table string, cols []string) (bool, error) {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE 1 = 0", strings.Join(cols, ", "), table))
	if err == nil {
		return true, nil
	}
	t := strings.ToLower(err.Error())
	if strings.Contains(t, "no such column") || strings.Contains(t, "unknown column") ||
		(strings.Contains(t, "column ") && strings.Contains(t, "does not exist")) || strings.Contains(t, "sqlstate 42703") {
		return false, nil
	}
	return false, err
}
