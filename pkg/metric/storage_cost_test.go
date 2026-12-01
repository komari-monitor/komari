package metric

// Function index: L17 storageCosts L68 rawCosts

// storageCosts and rawCosts supply the index, write preparation and raw sample workloads.
import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

var columnSink []string
var preparedSink []preparedMetricPoint

func storageCosts(t testing.TB) []costCase {
	declared := "\"NODE\" DESC, ts, id"
	cols := []string{"node", "ts", "id"}
	ddl := "CREATE INDEX x ON m (" + declared + ")"
	long := strings.Repeat("entity", 12)
	key := rollupKey{entityID: long, tagsHash: emptyTagsHash}
	dsn := "file:storage-cost-" + time.Now().UTC().Format("20060102150405.000000000") + "?mode=memory&cache=shared"
	s, err := Open(context.Background(), SQLite(dsn, WithRollupPolicy(RollupPolicy{Tiers: []RollupTier{{Interval: time.Minute, Retention: time.Hour}}})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateMetric(context.Background(), Definition{Name: "cpu", Type: TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatal(err)
	}
	cache := newRollupDictionaryCache()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	id, err := cache.seriesID(context.Background(), s, tx, "cpu", key, "{}")
	if err != nil {
		t.Fatal(err)
	}
	return []costCase{
		{"R72ColumnToken", 1, func() {
			costText = normalizeIndexColumn("  \"NODE\"\tDESC COLLATE A  ")
			if costText != "node" {
				t.Fatal(costText)
			}
		}},
		{"R73DDLColumns", 2, func() {
			columnSink = indexColumnsFromDDL(ddl)
			if !slices.Equal(columnSink, cols) {
				t.Fatal(columnSink)
			}
		}},
		{"R74IndexMatch", 1, func() {
			if !sameIndexColumns(cols, declared) {
				t.Fatal("column order")
			}
		}},
		{"R75DictionaryHit", 0, func() {
			got, err := cache.seriesID(context.Background(), s, tx, "cpu", key, "{}")
			if err != nil || got != id {
				t.Fatal(got, err)
			}
		}},
	}
}
func rawCosts(t testing.TB) []costCase {
	at := time.Unix(-1, 760000000)
	points := make([]Point, 256)
	samples := make([]rawSample, 256)
	for i := range points {
		points[i] = Point{MetricName: "cpu", EntityID: "e", Timestamp: at, Value: float64(i)}
		samples[i] = rawSample{int64(i) * 1000, float64(i), 1}
	}
	var base compressedRawSamples
	base.append(samples)
	return []costCase{
		{"R76PrepareRaw", 1, func() {
			var err error
			preparedSink, err = prepareMetricPoints(points)
			if err != nil || len(preparedSink) != 256 || preparedSink[255].timestamp != -240 || preparedSink[0].tagsHash != emptyTagsHash {
				t.Fatal(err)
			}
		}},
		{"R77BucketFloor", 0, func() {
			if !alignTime(at, 100*time.Millisecond).Equal(time.Unix(-1, 700000000)) {
				t.Fatal("floor")
			}
			if got := alignTime(time.Unix(0, 1<<62), time.Duration(1<<62+1)); !got.Equal(time.Unix(0, 0)) {
				t.Fatalf("large interval floor = %v, want Unix epoch", got)
			}
		}},
		{"R78CompressBatch", 3, func() {
			var c compressedRawSamples
			c.append(samples)
			if c.count != 256 || c.lastStamp != 255000 {
				t.Fatal(c.count)
			}
		}},
		{"R79LateAppend", 1, func() {
			c := rawSeries{compressed: base}
			c.compressed.data = slices.Clone(base.data)
			_, found := c.replaceCompressed(rawSample{256000, 42, 1})
			if found || c.compressed.count != 257 || c.compressed.lastStamp != 256000 {
				t.Fatal(found)
			}
		}},
		{"R80RawGrowth", 18, func() {
			p := rawBatchPoints{}
			// A query ending before the retention cutoff can yield endIndex < startIndex.
			p.grow(-1)
			for n := range 64 {
				p.grow(8)
				for j := range 8 {
					appendRawQueryPoint(&p, rawSeriesKey{entityID: "e"}, nil, nil, rawSample{value: float64(n*8 + j)}, nil)
				}
			}
			if len(p.points) != len(p.tagsHashes) || p.points[511].Value != 511 {
				t.Fatal(len(p.points))
			}
		}},
	}
}
