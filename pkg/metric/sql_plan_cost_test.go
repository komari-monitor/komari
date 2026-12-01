package metric

// Function index: L14 planCases

// planCases measures SQL rendering on complete plans, including the returned argument list.
import (
	"reflect"
	"strings"
	"testing"
)

var planSink renderedSQL

func planCases(t testing.TB) []costCase {
	tbl := tables{rollups: "sample_rollups", series: "sample_series"}
	fields := rollupReadSum | rollupReadLast
	cols := "r.series_id, r.bucket_milli, r.count, r.sum, r.last_val, r.last_ts_milli"
	read := rollupReadPlan{Fields: fields, ResolutionID: 2, StartMilli: 3, EndMilli: 4, SeriesIDs: []int64{9, 8, 7}}
	dict := seriesDictionaryPlan{MetricNames: []string{"cpu", "mem"}, EntityIDs: []string{"e"}, Tags: map[string]string{"zone": "tw"}}
	order := " ORDER BY r.bucket_milli ASC, r.series_id ASC, r.label_id ASC"
	q := " WHERE r.resolution_id = ? AND r.bucket_milli >= ? AND r.bucket_milli <= ? AND r.series_id IN "
	pgq := " WHERE r.resolution_id = $1 AND r.bucket_milli >= $2 AND r.bucket_milli <= $3 AND r.series_id = ANY($4::bigint[])"
	prefix := "SELECT " + cols + " FROM sample_rollups r"
	dp := "SELECT s.id, s.metric_name, s.entity_id, s.tags_hash, s.tags FROM sample_series s"
	dq := " WHERE s.metric_name IN (?, ?) AND s.entity_id IN (?) AND "
	end := " ORDER BY s.id ASC"
	var cases []costCase
	for _, c := range []struct {
		name  string
		d     dialect
		want  string
		args  []any
		limit int
	}{
		{"R66ReadSQLite", sqliteDialect{}, prefix + " INDEXED BY idx" + q + "(SELECT CAST(value AS INTEGER) FROM json_each(?))" + order, []any{int64(2), int64(3), int64(4), "[9,8,7]"}, 8},
		{"R67ReadMySQL", mysqlDialect{}, prefix + " FORCE INDEX (idx)" + q + "(?, ?, ?)" + order, []any{int64(2), int64(3), int64(4), int64(9), int64(8), int64(7)}, 6},
		{"R68ReadPG", postgresDialect{}, prefix + pgq + order, []any{int64(2), int64(3), int64(4), read.SeriesIDs}, 5},
		{"R69DictionarySQLite", sqliteDialect{}, dp + " INDEXED BY idx" + dq + `json_extract(s.tags, '$."zone"') = ?` + end, []any{"cpu", "mem", "e", "tw"}, 18},
		{"R70DictionaryMySQL", mysqlDialect{}, dp + " FORCE INDEX (idx)" + dq + `JSON_UNQUOTE(JSON_EXTRACT(s.tags, '$."zone"')) = ?` + end, []any{"cpu", "mem", "e", "tw"}, 18},
		{"R71DictionaryPG", postgresDialect{}, dp + " WHERE s.metric_name = ANY($1::text[]) AND s.entity_id = ANY($2::text[]) AND s.tags->>'zone' = $3" + end, []any{dict.MetricNames, dict.EntityIDs, "tw"}, 12},
	} {
		render := func() renderedSQL {
			if strings.Contains(c.name, "Dictionary") {
				return c.d.renderSeriesDictionary(tbl, "idx", dict)
			}
			return c.d.renderRollupRead(tbl, "idx", read)
		}
		got := render()
		if got.Query != c.want || !reflect.DeepEqual(got.Args, c.args) {
			t.Fatalf("%s got %+v want %s %v", c.name, got, c.want, c.args)
		}
		cases = append(cases, costCase{c.name, c.limit, func() { planSink = render() }})
	}
	return cases
}
