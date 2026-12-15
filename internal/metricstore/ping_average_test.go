package metricstore

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func TestPingAveragesExcludeLoss(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	start := time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	const interval = 5 * time.Minute
	var records []models.PingRecord
	for i := range 30 {
		ts := start.Add(time.Duration(i) * 10 * time.Second)
		v := -1
		if i == 0 {
			v = 168
		}
		records = append(records,
			models.PingRecord{Client: "a", TaskId: 1, Time: ts, Value: v},
			models.PingRecord{Client: "a", TaskId: 2, Time: ts, Value: 42},
			models.PingRecord{Client: "b", TaskId: 1, Time: ts, Value: 55},
			models.PingRecord{Client: "a", TaskId: 1, Time: ts.Add(interval), Value: -1},
		)
	}
	if err := writePingRecords(ctx, records); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushAllHot(ctx); err != nil {
		t.Fatal(err)
	}
	q := MetricsQuery{
		Store: s, Mode: QuerySeries, Source: SourceRollup, Grouping: GroupSeries,
		Entities: EntityScope{IDs: []string{"a", "b"}}, Start: start, End: start.Add(2 * interval),
		Specs: []MetricSpec{{Name: MetricPingLatency, Interval: interval, Aggregations: []Aggregation{AggAvg, AggLast}}},
	}
	for _, lossInterval := range []time.Duration{0, time.Minute, interval} {
		if lossInterval != 0 {
			q.Specs = append(q.Specs[:1], MetricSpec{Name: MetricPingLoss, Interval: lossInterval})
		}
		got, err := QueryMetrics(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		loss, ok := got.Values[MetricPingLoss]
		if ok != (lossInterval != 0) || got.Intervals[MetricPingLoss] != lossInterval {
			t.Fatalf("unexpected loss series for %v", lossInterval)
		}
		if lossInterval == interval {
			for _, p := range loss[AggAvg] {
				if p.EntityID == "a" && p.Tags["task_id"] == "1" && p.Bucket.Equal(start) && math.Abs(p.Value-29.0/30) > 1e-9 {
					t.Fatalf("loss changed: %v", loss)
				}
			}
		}
		pts := got.Values[MetricPingLatency][AggAvg]
		if len(pts) != 4 {
			t.Fatalf("unexpected averages: %v", pts)
		}
		for _, p := range pts {
			want, valid := 168.0, 1
			switch {
			case p.EntityID == "b":
				want, valid = 55, 30
			case p.Tags["task_id"] == "2":
				want, valid = 42, 30
			case p.Bucket.Equal(start.Add(interval)):
				want, valid = -1, 0
			}
			if p.Count != 30 || p.ValidCount() != valid || math.Abs(p.Value-want) > 1e-9 {
				t.Fatalf("loss interval %v: got %+v, want %v (%d valid)", lossInterval, p, want, valid)
			}
		}
		for _, p := range got.Values[MetricPingLatency][AggLast] {
			if p.EntityID == "a" && p.Tags["task_id"] == "1" && p.Value != -1 {
				t.Fatal("raw failure marker lost in last value")
			}
		}
	}
}

func TestPingAverageRequiresMatchingSamples(t *testing.T) {
	key := rollupKey{entityID: "a"}
	lat := metricSeriesAcc{
		spec:   BatchSeriesSpec{MetricName: MetricPingLatency, Aggregations: []Aggregation{AggAvg}},
		groups: map[rollupKey]*rollupAggState{key: {summary: &rollupBucket{min: -1, count: 4, sum: -3}}},
	}
	loss := map[rollupKey]*rollupAggState{key: {summary: &rollupBucket{count: 3, sum: 3}}}
	if p := lat.points(OrderAsc, loss)[AggAvg][0]; p.Value != -0.75 || p.ValidCount() != 4 {
		t.Fatalf("mismatched loss should be ignored: %+v", p)
	}
	loss[key].summary.count = 4
	if p := lat.points(OrderAsc, loss)[AggAvg][0]; p.Value != 0 || p.ValidCount() != 1 {
		t.Fatalf("zero latency is a valid success: %+v", p)
	}
}
