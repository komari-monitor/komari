package metricstore

import (
	"encoding/json"
	"fmt"
	"strings"
)

type tables struct {
	definitions string
	points      string
	series      string
	resolutions string
	labels      string
	rollups     string
	watermarks  string
	state       string
}

func newTables(prefix string) tables {
	return tables{
		definitions: prefix + "definitions",
		points:      prefix + "points",
		series:      prefix + "series",
		resolutions: prefix + "resolutions",
		labels:      prefix + "label_sets",
		rollups:     prefix + "rollups",
		watermarks:  prefix + "compaction_watermarks",
		state:       prefix + "store_state",
	}
}

func (d Driver) placeholder(n int) string {
	if d == DriverPostgreSQL {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func (d Driver) jsonPlaceholder(n int) string {
	if d == DriverPostgreSQL {
		return fmt.Sprintf("$%d::jsonb", n)
	}
	return "?"
}

func (d Driver) jsonType() string {
	switch d {
	case DriverPostgreSQL:
		return "JSONB"
	case DriverMySQL:
		return "JSON"
	default:
		return "TEXT"
	}
}

func (d Driver) blobType() string {
	switch d {
	case DriverPostgreSQL:
		return "BYTEA"
	case DriverMySQL:
		return "LONGBLOB"
	default:
		return "BLOB"
	}
}

func (d Driver) autoIncrementPK() string {
	switch d {
	case DriverPostgreSQL:
		return "BIGSERIAL PRIMARY KEY"
	case DriverMySQL:
		return "BIGINT AUTO_INCREMENT PRIMARY KEY"
	default:
		return "INTEGER PRIMARY KEY AUTOINCREMENT"
	}
}

func (d Driver) insertDefSQL(t tables) string {
	switch d {
	case DriverMySQL:
		return fmt.Sprintf(`INSERT INTO %s
			(name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE type=VALUES(type), unit=VALUES(unit), description=VALUES(description),
			retention_days=VALUES(retention_days), metadata=VALUES(metadata), updated_at_milli=VALUES(updated_at_milli)`, t.definitions)
	case DriverPostgreSQL:
		return fmt.Sprintf(`INSERT INTO %s
			(name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8)
			ON CONFLICT(name) DO UPDATE SET type=EXCLUDED.type, unit=EXCLUDED.unit, description=EXCLUDED.description,
			retention_days=EXCLUDED.retention_days, metadata=EXCLUDED.metadata, updated_at_milli=EXCLUDED.updated_at_milli`, t.definitions)
	default:
		return fmt.Sprintf(`INSERT INTO %s
			(name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET type=excluded.type, unit=excluded.unit, description=excluded.description,
			retention_days=excluded.retention_days, metadata=excluded.metadata, updated_at_milli=excluded.updated_at_milli`, t.definitions)
	}
}

func (d Driver) insertDefOnlySQL(t tables) string {
	ph := []string{
		d.placeholder(1), d.placeholder(2), d.placeholder(3), d.placeholder(4),
		d.placeholder(5), d.jsonPlaceholder(6), d.placeholder(7), d.placeholder(8),
	}
	return fmt.Sprintf("INSERT INTO %s (name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli) VALUES (%s)",
		t.definitions, strings.Join(ph, ", "))
}

func (d Driver) insertIgnoreSQL(table, cols, values string) string {
	switch d {
	case DriverMySQL:
		return fmt.Sprintf("INSERT IGNORE INTO %s %s VALUES %s", table, cols, values)
	case DriverPostgreSQL:
		return fmt.Sprintf("INSERT INTO %s %s VALUES %s ON CONFLICT DO NOTHING", table, cols, values)
	default:
		return fmt.Sprintf("INSERT OR IGNORE INTO %s %s VALUES %s", table, cols, values)
	}
}

func (d Driver) rollupUpsertSuffix() string {
	switch d {
	case DriverMySQL:
		return " ON DUPLICATE KEY UPDATE count=VALUES(count), sum=VALUES(sum), sum_sq=VALUES(sum_sq), min_val=VALUES(min_val), max_val=VALUES(max_val), first_val=VALUES(first_val), first_ts_milli=VALUES(first_ts_milli), last_val=VALUES(last_val), last_ts_milli=VALUES(last_ts_milli), digest=VALUES(digest), created_at_milli=VALUES(created_at_milli)"
	case DriverPostgreSQL:
		return " ON CONFLICT(series_id, resolution_id, label_id, bucket_milli) DO UPDATE SET count=EXCLUDED.count, sum=EXCLUDED.sum, sum_sq=EXCLUDED.sum_sq, min_val=EXCLUDED.min_val, max_val=EXCLUDED.max_val, first_val=EXCLUDED.first_val, first_ts_milli=EXCLUDED.first_ts_milli, last_val=EXCLUDED.last_val, last_ts_milli=EXCLUDED.last_ts_milli, digest=EXCLUDED.digest, created_at_milli=EXCLUDED.created_at_milli"
	default:
		return " ON CONFLICT(series_id, resolution_id, label_id, bucket_milli) DO UPDATE SET count=excluded.count, sum=excluded.sum, sum_sq=excluded.sum_sq, min_val=excluded.min_val, max_val=excluded.max_val, first_val=excluded.first_val, first_ts_milli=excluded.first_ts_milli, last_val=excluded.last_val, last_ts_milli=excluded.last_ts_milli, digest=excluded.digest, created_at_milli=excluded.created_at_milli"
	}
}

func sqlSingleQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

func sqlJSONPathQuoted(key string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(key, "\\", "\\\\"), "\"", "\\\"")
	return sqlSingleQuote("$.\"" + escaped + "\"")
}

func (d Driver) jsonExtractEquals(column, key, placeholder string) string {
	switch d {
	case DriverMySQL:
		return fmt.Sprintf("JSON_UNQUOTE(JSON_EXTRACT(%s, '%s')) = %s", column, sqlJSONPathQuoted(key), placeholder)
	case DriverPostgreSQL:
		return fmt.Sprintf("%s->>'%s' = %s", column, sqlSingleQuote(key), placeholder)
	default:
		return fmt.Sprintf("json_extract(%s, '%s') = %s", column, sqlJSONPathQuoted(key), placeholder)
	}
}

func (d Driver) deleteRollupsBatchSQL(table, where string, limit int) string {
	switch d {
	case DriverMySQL:
		return fmt.Sprintf("DELETE FROM %s WHERE %s LIMIT %d", table, where, limit)
	case DriverPostgreSQL:
		return fmt.Sprintf("DELETE FROM %s WHERE ctid IN (SELECT ctid FROM %s WHERE %s LIMIT %d)", table, table, where, limit)
	default:
		return fmt.Sprintf("DELETE FROM %s WHERE rowid IN (SELECT rowid FROM %s WHERE %s LIMIT %d)", table, table, where, limit)
	}
}

func (d Driver) maintenanceAction() MaintenanceAction {
	switch d {
	case DriverSQLite:
		return MaintenanceVacuum
	case DriverMySQL:
		return MaintenanceOptimize
	case DriverPostgreSQL:
		return MaintenanceVacuumFull
	default:
		return ""
	}
}

type seriesDictPlan struct {
	MetricNames []string
	EntityIDs   []string
	Tags        map[string]string
	OmitTags    bool
}

type rollupReadFields uint16

const (
	rollupReadSum rollupReadFields = 1 << iota
	rollupReadSumSq
	rollupReadMin
	rollupReadMax
	rollupReadFirst
	rollupReadLast
	rollupReadDigest
)

type rollupReadPlan struct {
	SeriesIDs    []int64
	ResolutionID int64
	StartMilli   int64
	EndMilli     int64
	Fields       rollupReadFields
}

const selectiveRollupSeriesLimit = 4

func (p rollupReadPlan) indexName(prefix string) string {
	if len(p.SeriesIDs) > 0 && len(p.SeriesIDs) <= selectiveRollupSeriesLimit {
		return prefix + "rollups_series_resolution_bucket_idx"
	}
	return prefix + "rollups_resolution_bucket_idx"
}

func (d Driver) renderSeriesDictionary(t tables, indexName string, plan seriesDictPlan) (string, []any) {
	cols := "s.id, s.metric_name, s.entity_id, s.tags_hash"
	if !plan.OmitTags {
		cols += ", s.tags"
	}
	if d == DriverPostgreSQL {
		args := []any{plan.MetricNames}
		parts := []string{"s.metric_name = ANY($1::text[])"}
		if len(plan.EntityIDs) > 0 {
			args = append(args, plan.EntityIDs)
			parts = append(parts, fmt.Sprintf("s.entity_id = ANY($%d::text[])", len(args)))
		}
		for _, k := range sortedKeys(plan.Tags) {
			args = append(args, plan.Tags[k])
			parts = append(parts, d.jsonExtractEquals("s.tags", k, d.placeholder(len(args))))
		}
		return fmt.Sprintf("SELECT %s FROM %s s WHERE %s ORDER BY s.id ASC", cols, t.series, strings.Join(parts, " AND ")), args
	}

	args := make([]any, 0, len(plan.MetricNames)+len(plan.EntityIDs)+len(plan.Tags))
	parts := []string{"s.metric_name IN (" + appendPlaceholders(d, &args, plan.MetricNames) + ")"}
	if len(plan.EntityIDs) > 0 {
		parts = append(parts, "s.entity_id IN ("+appendPlaceholders(d, &args, plan.EntityIDs)+")")
	}
	for _, k := range sortedKeys(plan.Tags) {
		args = append(args, plan.Tags[k])
		parts = append(parts, d.jsonExtractEquals("s.tags", k, d.placeholder(len(args))))
	}
	hint := " INDEXED BY " + indexName
	if d == DriverMySQL {
		hint = " FORCE INDEX (" + indexName + ")"
	}
	return fmt.Sprintf("SELECT %s FROM %s s%s WHERE %s ORDER BY s.id ASC", cols, t.series, hint, strings.Join(parts, " AND ")), args
}

func (d Driver) renderRollupRead(t tables, indexName string, plan rollupReadPlan) (string, []any) {
	cols := rollupReadColumns(plan.Fields)
	switch d {
	case DriverPostgreSQL:
		return fmt.Sprintf("SELECT %s FROM %s r WHERE r.resolution_id = $1 AND r.bucket_milli >= $2 AND r.bucket_milli <= $3 AND r.series_id = ANY($4::bigint[]) ORDER BY r.bucket_milli ASC, r.series_id ASC, r.label_id ASC",
			cols, t.rollups), []any{plan.ResolutionID, plan.StartMilli, plan.EndMilli, plan.SeriesIDs}
	case DriverMySQL:
		args := []any{plan.ResolutionID, plan.StartMilli, plan.EndMilli}
		ph := make([]string, len(plan.SeriesIDs))
		for i, id := range plan.SeriesIDs {
			args = append(args, id)
			ph[i] = "?"
		}
		return fmt.Sprintf("SELECT %s FROM %s r FORCE INDEX (%s) WHERE r.resolution_id = ? AND r.bucket_milli >= ? AND r.bucket_milli <= ? AND r.series_id IN (%s) ORDER BY r.bucket_milli ASC, r.series_id ASC, r.label_id ASC",
			cols, t.rollups, indexName, strings.Join(ph, ", ")), args
	default:
		seriesJSON, _ := json.Marshal(plan.SeriesIDs)
		return fmt.Sprintf("SELECT %s FROM %s r INDEXED BY %s WHERE r.resolution_id = ? AND r.bucket_milli >= ? AND r.bucket_milli <= ? AND r.series_id IN (SELECT CAST(value AS INTEGER) FROM json_each(?)) ORDER BY r.bucket_milli ASC, r.series_id ASC, r.label_id ASC",
			cols, t.rollups, indexName), []any{plan.ResolutionID, plan.StartMilli, plan.EndMilli, string(seriesJSON)}
	}
}

func rollupReadColumns(fields rollupReadFields) string {
	cols := []string{"r.series_id", "r.bucket_milli", "r.count"}
	if fields&rollupReadSum != 0 {
		cols = append(cols, "r.sum")
	}
	if fields&rollupReadSumSq != 0 {
		cols = append(cols, "r.sum_sq")
	}
	if fields&rollupReadMin != 0 {
		cols = append(cols, "r.min_val")
	}
	if fields&rollupReadMax != 0 {
		cols = append(cols, "r.max_val")
	}
	if fields&rollupReadFirst != 0 {
		cols = append(cols, "r.first_val", "r.first_ts_milli")
	}
	if fields&rollupReadLast != 0 {
		cols = append(cols, "r.last_val", "r.last_ts_milli")
	}
	if fields&rollupReadDigest != 0 {
		cols = append(cols, "r.digest")
	}
	return strings.Join(cols, ", ")
}

func appendPlaceholders[T any](d Driver, args *[]any, values []T) string {
	ph := make([]string, len(values))
	for i, v := range values {
		*args = append(*args, v)
		ph[i] = d.placeholder(len(*args))
	}
	return strings.Join(ph, ", ")
}
