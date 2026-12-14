package metricstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type normalizedIndex struct {
	name, table, columns string
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) Migrate(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	for _, stmt := range s.normalizedSchemaStatements() {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := s.createNormalizedIndexes(ctx); err != nil {
		return err
	}
	if s.cfg.Driver == DriverSQLite {
		_, err := s.db.ExecContext(ctx, "PRAGMA optimize")
		return err
	}
	return nil
}

func (s *Store) normalizedSchemaStatements() []string {
	d := s.cfg.Driver
	jt, pk := d.jsonType(), d.autoIncrementPK()
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			name VARCHAR(191) PRIMARY KEY, type VARCHAR(32) NOT NULL,
			unit VARCHAR(64) NOT NULL DEFAULT '', description TEXT NOT NULL,
			retention_days INTEGER NOT NULL DEFAULT 0, metadata %s NOT NULL,
			created_at_milli BIGINT NOT NULL, updated_at_milli BIGINT NOT NULL
		)`, s.tables.definitions, jt),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id %s, labels_hash VARCHAR(64) NOT NULL, labels %s NOT NULL,
			UNIQUE(labels_hash)
		)`, s.tables.labels, pk, jt),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id %s, metric_name VARCHAR(191) NOT NULL, entity_id VARCHAR(191) NOT NULL,
			tags_hash VARCHAR(64) NOT NULL, tags %s NOT NULL,
			UNIQUE(metric_name, entity_id, tags_hash),
			FOREIGN KEY (metric_name) REFERENCES %s(name) ON DELETE CASCADE
		)`, s.tables.series, pk, jt, s.tables.definitions),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id %s, resolution_milli BIGINT NOT NULL, UNIQUE(resolution_milli)
		)`, s.tables.resolutions, pk),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			series_id BIGINT NOT NULL, resolution_id BIGINT NOT NULL, label_id BIGINT NOT NULL, bucket_milli BIGINT NOT NULL,
			count BIGINT NOT NULL, sum DOUBLE PRECISION NOT NULL, sum_sq DOUBLE PRECISION NOT NULL,
			min_val DOUBLE PRECISION NOT NULL, max_val DOUBLE PRECISION NOT NULL,
			first_val DOUBLE PRECISION NOT NULL, first_ts_milli BIGINT NOT NULL,
			last_val DOUBLE PRECISION NOT NULL, last_ts_milli BIGINT NOT NULL,
			digest %s, created_at_milli BIGINT NOT NULL,
			UNIQUE(series_id, resolution_id, label_id, bucket_milli),
			FOREIGN KEY (series_id) REFERENCES %s(id) ON DELETE CASCADE,
			FOREIGN KEY (resolution_id) REFERENCES %s(id) ON DELETE CASCADE,
			FOREIGN KEY (label_id) REFERENCES %s(id) ON DELETE CASCADE
		)`, s.tables.rollups, d.blobType(), s.tables.series, s.tables.resolutions, s.tables.labels),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			state_key VARCHAR(64) PRIMARY KEY, phase VARCHAR(32) NOT NULL,
			upper_rowid BIGINT NOT NULL, cursor_rowid BIGINT NOT NULL,
			updated_at_milli BIGINT NOT NULL
		)`, s.tables.state),
	}
}

func normalizedIndexesFor(prefix string, t tables) []normalizedIndex {
	return []normalizedIndex{
		{name: prefix + "series_metric_entity_idx", table: t.series, columns: "metric_name, entity_id"},
		{name: prefix + "rollups_resolution_bucket_idx", table: t.rollups, columns: "resolution_id, bucket_milli, series_id, label_id"},
		{name: prefix + "rollups_series_resolution_bucket_idx", table: t.rollups, columns: "series_id, resolution_id, bucket_milli"},
	}
}

func (s *Store) normalizedIndexes() []normalizedIndex {
	return normalizedIndexesFor(s.cfg.TablePrefix, s.tables)
}

func (s *Store) createNormalizedIndexes(ctx context.Context) error {
	_ = s.rebuildStaleIndexes(ctx)
	if s.cfg.Driver == DriverMySQL {
		for _, idx := range s.normalizedIndexes() {
			exists, err := s.mysqlIndexExists(ctx, idx.table, idx.name)
			if err != nil {
				return err
			}
			if !exists {
				if _, err := s.db.ExecContext(ctx, fmt.Sprintf("CREATE INDEX %s ON %s (%s)", idx.name, idx.table, idx.columns)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return s.createPortableNormalizedIndexes(ctx, s.db)
}

func (s *Store) createPortableNormalizedIndexes(ctx context.Context, exec sqlExecer) error {
	for _, idx := range s.normalizedIndexes() {
		if _, err := exec.ExecContext(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s)", idx.name, idx.table, idx.columns)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dropNormalizedIndexes(ctx context.Context) error {
	for _, idx := range s.normalizedIndexes() {
		if err := s.dropIndex(ctx, idx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dropIndex(ctx context.Context, idx normalizedIndex) error {
	if s.cfg.Driver == DriverMySQL {
		exists, err := s.mysqlIndexExists(ctx, idx.table, idx.name)
		if err != nil || !exists {
			return err
		}
		_, err = s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", idx.table, idx.name))
		return err
	}
	_, err := s.db.ExecContext(ctx, "DROP INDEX IF EXISTS "+idx.name)
	return err
}

func (s *Store) mysqlIndexExists(ctx context.Context, table, index string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ? LIMIT 1`,
		table, index).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) rebuildStaleIndexes(ctx context.Context) error {
	for _, idx := range s.normalizedIndexes() {
		existing, found, err := s.indexColumns(ctx, idx)
		if err != nil {
			return err
		}
		if !found || sameIndexColumns(existing, idx.columns) {
			continue
		}
		if s.cfg.Driver != DriverMySQL {
			if err := s.dropIndex(ctx, idx); err != nil {
				return err
			}
			continue
		}
		staging := idx.name + "_rebuild"
		if err := s.dropIndex(ctx, normalizedIndex{name: staging, table: idx.table}); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("CREATE INDEX %s ON %s (%s)", staging, idx.table, idx.columns)); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", idx.table, idx.name)); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME INDEX %s TO %s", idx.table, staging, idx.name)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) indexColumns(ctx context.Context, idx normalizedIndex) ([]string, bool, error) {
	if s.cfg.Driver == DriverMySQL {
		rows, err := s.db.QueryContext(ctx,
			"SELECT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ? ORDER BY SEQ_IN_INDEX",
			idx.table, idx.name)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		var cols []string
		for rows.Next() {
			var col string
			if err := rows.Scan(&col); err != nil {
				return nil, false, err
			}
			cols = append(cols, normalizeIndexColumn(col))
		}
		return cols, len(cols) > 0, rows.Err()
	}
	query := "SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?"
	if s.cfg.Driver == DriverPostgreSQL {
		query = "SELECT pg_get_indexdef(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relname = $1 AND c.relkind = 'i'"
	}
	var stmt sql.NullString
	err := s.db.QueryRowContext(ctx, query, idx.name).Scan(&stmt)
	if err == sql.ErrNoRows || !stmt.Valid {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return indexColumnsFromDDL(stmt.String), true, nil
}

func indexColumnsFromDDL(stmt string) []string {
	open, closing := strings.Index(stmt, "("), strings.LastIndex(stmt, ")")
	if open < 0 || closing <= open {
		return nil
	}
	parts := strings.Split(stmt[open+1:closing], ",")
	cols := make([]string, 0, len(parts))
	for _, p := range parts {
		cols = append(cols, normalizeIndexColumn(p))
	}
	return cols
}

func normalizeIndexColumn(col string) string {
	col = strings.ToLower(strings.TrimSpace(col))
	if fields := strings.Fields(col); len(fields) > 0 {
		col = fields[0]
	}
	return strings.Trim(col, "\"`'[]")
}

func sameIndexColumns(existing []string, declared string) bool {
	want := strings.Split(declared, ",")
	if len(existing) != len(want) {
		return false
	}
	for i, col := range want {
		if existing[i] != normalizeIndexColumn(col) {
			return false
		}
	}
	return true
}
