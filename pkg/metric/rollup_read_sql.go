package metric

// Function index: L19 columns L41 indexName L65 renderSeriesDictionary L69 renderSeriesDictionary
// L73 renderSeriesDictionary L84 renderExpandedSeriesDictionary L99 finishDictionary L115 bindQuestions
// L122 renderRollupRead L131 renderRollupRead L143 renderRollupRead L151 rollupReadColumns

import (
	"encoding/json"
	"strings"
)

type seriesDictionaryPlan struct {
	MetricNames []string
	EntityIDs   []string
	Tags        map[string]string
	OmitTags    bool
}

func (p seriesDictionaryPlan) columns() string {
	const base = "s.id, s.metric_name, s.entity_id, s.tags_hash"
	if p.OmitTags {
		return base
	}
	return base + ", s.tags"
}

type rollupReadPlan struct {
	SeriesIDs    []int64
	ResolutionID int64
	StartMilli   int64
	EndMilli     int64
	Fields       rollupReadFields
}

// Small resolved series sets should seek directly into each series, rather than
// scan every series in the selected time range. Keep the time-first scan for
// broad batches, where many separate seeks and the final sort cost more. This
// bounded heuristic needs no extra cardinality query and also covers tag filters.
const selectiveRollupSeriesLimit = 4

func (p rollupReadPlan) indexName(prefix string) string {
	if len(p.SeriesIDs) > 0 && len(p.SeriesIDs) <= selectiveRollupSeriesLimit {
		return prefix + "rollups_series_resolution_bucket_idx"
	}
	return prefix + "rollups_resolution_bucket_idx"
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

type renderedSQL struct {
	Query string
	Args  []any
}

func (d sqliteDialect) renderSeriesDictionary(tables tables, indexName string, plan seriesDictionaryPlan) renderedSQL {
	return renderExpandedSeriesDictionary(d, tables, " INDEXED BY "+indexName, plan)
}

func (d mysqlDialect) renderSeriesDictionary(tables tables, indexName string, plan seriesDictionaryPlan) renderedSQL {
	return renderExpandedSeriesDictionary(d, tables, " FORCE INDEX ("+indexName+")", plan)
}

func (d postgresDialect) renderSeriesDictionary(tables tables, _ string, plan seriesDictionaryPlan) renderedSQL {
	args := make([]any, 0, 2+len(plan.Tags))
	args = append(args, plan.MetricNames)
	where := "s.metric_name = ANY($1::text[])"
	if len(plan.EntityIDs) > 0 {
		args = append(args, plan.EntityIDs)
		where += " AND s.entity_id = ANY($2::text[])"
	}
	return finishDictionary(d, tables, "", plan, where, args)
}

func renderExpandedSeriesDictionary(d dialect, tables tables, indexHint string, plan seriesDictionaryPlan) renderedSQL {
	args := make([]any, 0, len(plan.MetricNames)+len(plan.EntityIDs)+len(plan.Tags))
	where := "s.metric_name IN (" + bindQuestions(len(plan.MetricNames)) + ")"
	for _, name := range plan.MetricNames {
		args = append(args, name)
	}
	if len(plan.EntityIDs) > 0 {
		where += " AND s.entity_id IN (" + bindQuestions(len(plan.EntityIDs)) + ")"
		for _, id := range plan.EntityIDs {
			args = append(args, id)
		}
	}
	return finishDictionary(d, tables, indexHint, plan, where, args)
}

func finishDictionary(d dialect, tables tables, hint string, plan seriesDictionaryPlan, where string, args []any) renderedSQL {
	var query strings.Builder
	prefix := "SELECT " + plan.columns() + " FROM " + tables.series + " s" + hint + " WHERE "
	const order = " ORDER BY s.id ASC"
	query.Grow(len(prefix) + len(where) + len(order) + 48*len(plan.Tags))
	query.WriteString(prefix)
	query.WriteString(where)
	for _, key := range sortedKeys(plan.Tags) {
		args = append(args, plan.Tags[key])
		query.WriteString(" AND ")
		query.WriteString(d.jsonExtractEquals("s.tags", key, d.placeholder(len(args))))
	}
	query.WriteString(order)
	return renderedSQL{Query: query.String(), Args: args}
}

func bindQuestions(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

const rollupTimeFilter = " WHERE r.resolution_id = ? AND r.bucket_milli >= ? AND r.bucket_milli <= ? AND r.series_id IN "
const rollupRowOrder = " ORDER BY r.bucket_milli ASC, r.series_id ASC, r.label_id ASC"

func (d sqliteDialect) renderRollupRead(tables tables, indexName string, plan rollupReadPlan) renderedSQL {
	seriesJSON, _ := json.Marshal(plan.SeriesIDs)
	args := []any{plan.ResolutionID, plan.StartMilli, plan.EndMilli, string(seriesJSON)}
	return renderedSQL{
		Query: "SELECT " + rollupReadColumns(plan.Fields) + " FROM " + tables.rollups + " r INDEXED BY " + indexName + rollupTimeFilter + "(SELECT CAST(value AS INTEGER) FROM json_each(?))" + rollupRowOrder,
		Args:  args,
	}
}

func (d mysqlDialect) renderRollupRead(tables tables, indexName string, plan rollupReadPlan) renderedSQL {
	args := make([]any, 0, 3+len(plan.SeriesIDs))
	args = append(args, plan.ResolutionID, plan.StartMilli, plan.EndMilli)
	for _, seriesID := range plan.SeriesIDs {
		args = append(args, seriesID)
	}
	return renderedSQL{
		Query: "SELECT " + rollupReadColumns(plan.Fields) + " FROM " + tables.rollups + " r FORCE INDEX (" + indexName + ")" + rollupTimeFilter + "(" + bindQuestions(len(plan.SeriesIDs)) + ")" + rollupRowOrder,
		Args:  args,
	}
}

func (d postgresDialect) renderRollupRead(tables tables, _ string, plan rollupReadPlan) renderedSQL {
	args := []any{plan.ResolutionID, plan.StartMilli, plan.EndMilli, plan.SeriesIDs}
	return renderedSQL{
		Query: "SELECT " + rollupReadColumns(plan.Fields) + " FROM " + tables.rollups + " r WHERE r.resolution_id = $1 AND r.bucket_milli >= $2 AND r.bucket_milli <= $3 AND r.series_id = ANY($4::bigint[])" + rollupRowOrder,
		Args:  args,
	}
}

func rollupReadColumns(fields rollupReadFields) string {
	var b strings.Builder
	b.Grow(192)
	b.WriteString("r.series_id, r.bucket_milli, r.count")
	if fields&rollupReadSum != 0 {
		b.WriteString(", r.sum")
	}
	if fields&rollupReadSumSq != 0 {
		b.WriteString(", r.sum_sq")
	}
	if fields&rollupReadMin != 0 {
		b.WriteString(", r.min_val")
	}
	if fields&rollupReadMax != 0 {
		b.WriteString(", r.max_val")
	}
	if fields&rollupReadFirst != 0 {
		b.WriteString(", r.first_val, r.first_ts_milli")
	}
	if fields&rollupReadLast != 0 {
		b.WriteString(", r.last_val, r.last_ts_milli")
	}
	if fields&rollupReadDigest != 0 {
		b.WriteString(", r.digest")
	}
	return b.String()
}
