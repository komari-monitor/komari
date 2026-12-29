package metricstore

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func TestPingDistributionsAndRecordBuckets(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	start := time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	for client, values := range map[string][]int{
		"last-failed": {20, 20, 20, 20, -1},
		"last-ok":     {20, -1, -1, -1, 20},
		"zero":        {-1, 0, 40},
		"outage":      {-1, -1},
		"clean":       {10, 10, 10, 10, 10, 90, 90, 90, 90, 90},
	} {
		for i, v := range values {
			if err := WritePingRecord(ctx, models.PingRecord{Client: client, TaskId: 1, Time: start.Add(time.Duration(i) * 12 * time.Second), Value: v}); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func() {
		t.Helper()
		end := start.Add(2 * time.Minute)
		buckets, err := GetPingBuckets(ctx, "", 1, start, end)
		if err != nil {
			t.Fatal(err)
		}
		if len(buckets) != 6 {
			t.Fatalf("got %d buckets", len(buckets))
		}
		var clean []AggregatePoint
		for _, b := range buckets {
			if b.Client == "clean" {
				clean = append(clean, b.Latency)
				continue
			}
			want := map[string][6]int{
				"last-failed": {5, 4, 20, 20, 20, -1},
				"last-ok":     {5, 2, 20, 20, 20, 20},
				"zero":        {3, 2, 0, 40, 20, 40},
				"outage":      {2, 0, -1, -1, -1, -1},
			}[b.Client]
			if got := [6]int{b.Latency.Count, b.ValidCount(), b.Min, b.Max, int(b.Latency.Value), b.Last}; got != want {
				t.Errorf("%s got %v want %v", b.Client, got, want)
			}
		}
		p50, p99 := PingPercentiles(clean)
		if p50 == nil || *p50 != 50 || p99 == nil || *p99 != 90 {
			t.Fatalf("expected full-window median 50 and p99 90, got %v %v", p50, p99)
		}
		for _, agg := range []Aggregation{AggMin, AggP50, AggP99} {
			r, err := QueryMetrics(ctx, MetricsQuery{
				Store: s, Mode: QuerySeries, Source: SourceRollup,
				Entities: EntityScope{IDs: []string{"last-failed", "last-ok"}},
				Specs:    []MetricSpec{{Name: MetricPingLatency, Interval: 5 * time.Minute, Aggregations: []Aggregation{agg}}},
				Start:    start, End: end, Grouping: GroupMerged,
			})
			if err != nil {
				t.Fatal(err)
			}
			pts := r.Values[MetricPingLatency][agg]
			if len(pts) != 1 || pts[0].Count != 10 || pts[0].ValidCount() != 6 || pts[0].Value != 20 {
				t.Fatalf("%s got %+v", agg, pts)
			}
		}
	}
	check()
	if err := s.FlushAllHot(ctx); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := s.FlushCoarse(ctx, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestMixedPingDigestCompression(t *testing.T) {
	d := NewTDigest(8)
	for i := range 4000 {
		d.Add(float64(i%100-1), 1)
	}
	stored, err := DecodeTDigest(d.Encode())
	if err != nil {
		t.Fatal(err)
	}
	stored.excludeFailedPings(40)
	if stored.Count() != 3960 || stored.min != 0 || math.Abs(stored.Quantile(.5)-49) > 3 {
		t.Fatalf("unexpected compressed stats %+v", stored)
	}
	// An old centroid containing one failure and three 20ms probes.
	old := &TDigest{min: -1, max: 20, count: 4, compression: 30, processed: true, centroids: []centroid{{mean: 14.75, weight: 4}}}
	old.excludeFailedPings(1)
	if old.Count() != 3 || old.min != 20 || old.Quantile(.5) != 20 {
		t.Fatalf("unexpected legacy correction %+v", old)
	}
}

func TestPingPercentilesRespectRepeatedProbes(t *testing.T) {
	// Nine probes in a constant bucket carry nine ranks, not one midpoint.
	pts := []AggregatePoint{{Value: 10, Count: 9}, {Value: 90, Count: 1}}
	p50, p99 := PingPercentiles(pts)
	if p50 == nil || p99 == nil {
		t.Fatal("missing percentiles")
	}
	if *p50 != 10 || *p99 != 90 {
		t.Fatalf("p50=%v p99=%v, want 10 and 90", *p50, *p99)
	}
}
