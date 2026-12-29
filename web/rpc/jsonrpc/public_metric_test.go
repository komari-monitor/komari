package jsonrpc

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestMetricQueryParamsRequireRFC3339Time(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		wantErr bool
	}{
		{name: "RFC3339", value: "2026-07-17T09:30:00.123456789+08:00"},
		{name: "offset free", value: "2026-07-17 09:30:00.123456789", wantErr: true},
		{name: "Unix number", value: float64(1_752_720_600), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := &rpc.JsonRpcRequest{Params: map[string]any{"start": test.value}}
			var params publicMetricQueryParams
			err := req.BindParams(&params)
			if (err != nil) != test.wantErr {
				t.Fatalf("BindParams() error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil {
				want := time.Date(2026, 7, 17, 1, 30, 0, 123456789, time.UTC)
				if params.Start == nil || !params.Start.Equal(want) {
					t.Fatalf("start = %v, want %s", params.Start, want)
				}
			}
		})
	}
}

func TestMetricQueryParamsIgnoreRemovedDownsampleFlags(t *testing.T) {
	req := &rpc.JsonRpcRequest{Params: map[string]any{
		"metric_key":                  "cpu.usage",
		"downsample":                  false,
		"server_downsample":           false,
		"downsample_by_metric":        map[string]bool{"cpu.usage": false},
		"server_downsample_by_metric": map[string]bool{"cpu.usage": false},
		"max_points":                  123,
	}}
	var params publicMetricQueryParams
	if err := req.BindParams(&params); err != nil {
		t.Fatalf("removed downsample flags should be ignored: %v", err)
	}
	if params.MetricKey != "cpu.usage" || params.MaxPoints != 123 {
		t.Fatalf("remaining query params were not bound: %#v", params)
	}
}

func TestSplitPublicMetricSeriesKeepsTagSeries(t *testing.T) {
	baseTime := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	base := publicMetricSeries{
		MetricKey: "gpu.device.usage",
		EntityID:  "node-a",
		Points: []publicMetricPoint{
			{Time: baseTime, Value: publicMetricValue(10), Count: 2, Tags: map[string]string{"device_index": "0"}},
			{Time: baseTime, Value: publicMetricValue(80), Count: 2, Tags: map[string]string{"device_index": "1"}},
			{Time: baseTime.Add(time.Minute), Value: publicMetricValue(20), Count: 2, Tags: map[string]string{"device_index": "0"}},
		},
	}

	got := splitPublicMetricSeries(base)
	if len(got) != 2 {
		t.Fatalf("expected 2 tag series, got %d: %#v", len(got), got)
	}
	if got[0].Tags["device_index"] != "0" || got[0].Count != 2 {
		t.Fatalf("unexpected first series: %#v", got[0])
	}
	if got[1].Tags["device_index"] != "1" || got[1].Count != 1 {
		t.Fatalf("unexpected second series: %#v", got[1])
	}
	if got[0].Points[0].Tags["device_index"] != "0" || got[1].Points[0].Tags["device_index"] != "1" {
		t.Fatalf("point tags were not preserved: %#v", got)
	}
}

func TestPublicMetricJSONIncludesOnlyTags(t *testing.T) {
	pointTime := time.Date(2026, 6, 18, 0, 0, 0, 123456789, time.UTC)
	payload, err := json.Marshal(publicMetricSeries{
		MetricKey: "ping.loss",
		EntityID:  "node-a",
		Tags:      map[string]string{"task_id": "7"},
		Points: []publicMetricPoint{{
			Time:  pointTime,
			Value: publicMetricValue(0),
			Tags:  map[string]string{"task_id": "7"},
		}},
	})
	if err != nil {
		t.Fatalf("marshal series: %v", err)
	}
	text := string(payload)
	if !strings.Contains(text, `"tags":{"task_id":"7"}`) {
		t.Fatalf("series tags missing: %s", text)
	}
	if strings.Contains(text, `"tag":`) {
		t.Fatalf("legacy tag field should not be serialized: %s", text)
	}
	if !strings.Contains(text, `"time":"2026-06-18T00:00:00.123456789Z"`) {
		t.Fatalf("metric time is not UTC RFC3339Nano: %s", text)
	}
}

func TestAdaptiveFillPublicMetricSeriesUsesObservedInterval(t *testing.T) {
	base := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	series := publicMetricSeries{
		MetricKey:       "cpu.usage",
		EntityID:        "node-a",
		FillEmpty:       true,
		IntervalSeconds: 1,
		Tags:            map[string]string{"core": "0"},
	}
	for i := 0; i < 10; i++ {
		series.Points = append(series.Points, publicMetricPoint{
			Time:  base.Add(time.Duration(i) * time.Minute),
			Value: publicMetricValue(float64(i)),
		})
	}

	got := adaptiveFillPublicMetricSeries(series, base, base.Add(9*time.Minute))
	if got.IntervalSeconds != 60 {
		t.Fatalf("expected observed 60s interval, got %v", got.IntervalSeconds)
	}
	if len(got.Points) != 10 {
		t.Fatalf("regular sparse series should not gain null buckets, got %#v", got.Points)
	}
	for _, point := range got.Points {
		if point.Value == nil {
			t.Fatalf("regular sparse series gained a null point: %#v", got.Points)
		}
	}
}

func TestAdaptiveFillPublicMetricSeriesAddsCompactGapsAndBounds(t *testing.T) {
	base := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	tags := map[string]string{"device_index": "0"}
	series := publicMetricSeries{
		MetricKey:       "gpu.device.usage",
		EntityID:        "node-a",
		IntervalSeconds: 1,
		Tags:            tags,
		Points: []publicMetricPoint{
			{Time: base, Value: publicMetricValue(10)},
			{Time: base.Add(time.Minute), Value: publicMetricValue(20)},
			{Time: base.Add(2 * time.Minute), Value: publicMetricValue(30)},
			{Time: base.Add(4 * time.Minute), Value: publicMetricValue(40)},
		},
	}
	start := base.Add(-30 * time.Second)
	end := base.Add(4*time.Minute + 30*time.Second)
	got := adaptiveFillPublicMetricSeries(series, start, end)
	if got.IntervalSeconds != 60 {
		t.Fatalf("expected observed 60s interval, got %v", got.IntervalSeconds)
	}
	if len(got.Points) != 6 {
		t.Fatalf("expected four values, one gap and one leading bound, got %#v", got.Points)
	}
	wantNullTimes := map[time.Time]bool{
		start:                     true,
		base.Add(3 * time.Minute): true,
	}
	for _, point := range got.Points {
		if point.Value != nil {
			continue
		}
		if !wantNullTimes[point.Time] {
			t.Fatalf("unexpected null point at %s: %#v", point.Time, got.Points)
		}
		if point.Tags["device_index"] != "0" {
			t.Fatalf("adaptive null point lost tags: %#v", point)
		}
		delete(wantNullTimes, point.Time)
	}
	if len(wantNullTimes) != 0 {
		t.Fatalf("missing expected null points: %#v", wantNullTimes)
	}
}

func TestAdaptiveFillPublicMetricSeriesNeverEndsWithNullAfterData(t *testing.T) {
	base := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	series := publicMetricSeries{
		MetricKey:       "cpu.usage",
		EntityID:        "node-a",
		IntervalSeconds: 60,
		Points: []publicMetricPoint{
			{Time: base, Value: publicMetricValue(10)},
			{Time: base.Add(time.Minute), Value: publicMetricValue(20)},
		},
	}
	got := adaptiveFillPublicMetricSeries(series, base, base.Add(time.Hour))
	if len(got.Points) == 0 || got.Points[len(got.Points)-1].Value == nil {
		t.Fatalf("series ended with an empty chart bucket: %#v", got.Points)
	}
}

func TestPublicPingStatsFromAggregateGroupsUsesTaskNamesAndLossMetric(t *testing.T) {
	base := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	taskMap := map[string]models.PingTask{
		"1": {Id: 1, Name: "Tokyo ICMP", Type: "icmp", Interval: 60},
	}
	groups := publicPingMetricAggregateGroups{
		Avg: map[string][]metricstore.AggregatePoint{
			"1": {
				{Bucket: base, Count: 2, Value: 20},
				{Bucket: base.Add(time.Minute), Count: 2, Value: 40},
			},
		},
		Min: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 12}},
		},
		Max: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 92}},
		},
		Last: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base.Add(time.Minute), Count: 1, Value: 44}},
		},
		P50: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 30}},
		},
		P99: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 80}},
		},
		StdDev: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 8}},
		},
		Loss: map[string][]metricstore.AggregatePoint{
			"1": {{Bucket: base, Count: 4, Value: 0.25}},
		},
	}

	stats := publicPingStatsFromAggregateGroups("node-a", groups, taskMap, nil)
	if len(stats) != 1 {
		t.Fatalf("expected one stat, got %#v", stats)
	}
	got := stats[0]
	if got.Name != "Tokyo ICMP" || got.Type != "icmp" || got.Interval != 60 {
		t.Fatalf("task metadata not applied: %#v", got)
	}
	if got.Total != 4 || got.Valid != 3 {
		t.Fatalf("unexpected totals: %#v", got)
	}
	if got.Loss != 25 || got.LossApproximate {
		t.Fatalf("loss should come from ping.loss metric: %#v", got)
	}
	if got.Min == nil || *got.Min != 12 || got.Max == nil || *got.Max != 92 || got.Avg == nil || *got.Avg != 30 {
		t.Fatalf("latency stats mismatch: %#v", got)
	}
	if math.Abs(got.P99P50Ratio-1.6666666666666667) > 0.000001 {
		t.Fatalf("unexpected volatility ratio: %#v", got)
	}
}

func TestPublicPingStatsVolatilityWithZeroMedian(t *testing.T) {
	groups := publicPingMetricAggregateGroups{
		Avg: map[string][]metricstore.AggregatePoint{"1": {{Count: 5, Value: 20}}},
		P50: map[string][]metricstore.AggregatePoint{"1": {{Count: 5, Value: 0}}},
		P99: map[string][]metricstore.AggregatePoint{"1": {{Count: 5, Value: 100}}},
	}
	stats := publicPingStatsFromAggregateGroups("node-a", groups, nil, nil)
	if len(stats) != 1 || stats[0].P99P50Ratio != 10 {
		t.Fatalf("want volatility 10 for P50=0 and P99=100, got %+v", stats)
	}
}

func TestPingStatsWeightBySuccessfulProbes(t *testing.T) {
	ctx := context.Background()
	store, err := metricstore.Open(ctx, metricstore.DefaultStoreConfig(metricstore.DriverSQLite, filepath.Join(t.TempDir(), "ping.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := metricstore.EnsureBuiltinMetricDefinitions(ctx, store); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Minute).Add(-5 * time.Minute)
	tags := map[string]string{"task_id": "1"}
	var input []metricstore.Point
	// One success in the first minute, three in the second, then a full outage.
	for i, v := range []float64{168, -1, -1, 100, 100, 100, -1, -1, -1} {
		ts := start.Add(time.Duration(i) * 20 * time.Second)
		loss := 0.0
		if v < 0 {
			loss = 1
		}
		input = append(input,
			metricstore.Point{MetricName: metricstore.MetricPingLatency, EntityID: "a", Tags: tags, Timestamp: ts, Value: v},
			metricstore.Point{MetricName: metricstore.MetricPingLoss, EntityID: "a", Tags: tags, Timestamp: ts, Value: loss},
		)
	}
	if err := store.WriteBatch(ctx, input); err != nil {
		t.Fatal(err)
	}
	result, err := metricstore.QueryMetrics(ctx, metricstore.MetricsQuery{
		Store: store, Mode: metricstore.QuerySeries, Source: metricstore.SourceRollup,
		Specs: []metricstore.MetricSpec{
			{Name: metricstore.MetricPingLatency, Interval: time.Minute, Aggregations: []metricstore.Aggregation{metricstore.AggAvg, metricstore.AggStdDev}},
			{Name: metricstore.MetricPingLoss, Interval: time.Minute},
		},
		Entities: metricstore.EntityScope{IDs: []string{"a"}}, Grouping: metricstore.GroupSeries,
		Start: start, End: start.Add(3 * time.Minute), Fill: metricstore.FillPolicy{PingNegativeAsNull: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	groups := buildPingMetricGroups(result.Values[metricstore.MetricPingLatency], result.Values[metricstore.MetricPingLoss][metricstore.AggAvg])
	stats := publicPingStatsFromAggregateGroups("a", groups["a"], nil, nil)
	if len(stats) != 1 || stats[0].Total != 9 || stats[0].Valid != 4 || stats[0].Avg == nil || *stats[0].Avg != 117 {
		t.Fatalf("want (168 + 3*100)/4 = 117 ms from 4/9 valid probes, got %+v", stats)
	}
	if stats[0].StdDev == nil || math.Abs(*stats[0].StdDev-math.Sqrt(867)) > 1e-9 {
		t.Fatalf("want population stddev sqrt(867) over 168,100,100,100, got %+v", stats)
	}
	for _, series := range result.Filled {
		if series.MetricName == metricstore.MetricPingLatency && series.Aggregation == metricstore.AggAvg {
			if len(series.Points) != 3 || series.Points[0].Value == nil || *series.Points[0].Value != 168 || series.Points[2].Value != nil {
				t.Fatalf("unexpected chart values: %+v", series.Points)
			}
		}
	}
}

func TestPublicPingMetricStatsIncludesZeroVolatility(t *testing.T) {
	payload, err := json.Marshal(publicPingMetricTaskStats{
		EntityID:    "node-a",
		TaskID:      "1",
		Total:       1,
		Valid:       1,
		P99P50Ratio: 0,
	})
	if err != nil {
		t.Fatalf("marshal ping stats: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal ping stats: %v", err)
	}
	if value, ok := decoded["p99_p50_ratio"]; !ok || value != float64(0) {
		t.Fatalf("zero volatility must be present, got %s", payload)
	}
}

func TestMetricDownsampleIntervalCeilsToStandardInterval(t *testing.T) {
	got := metricstore.DownsampleInterval(30*24*time.Hour, 500, true)
	if got != 2*time.Hour {
		t.Fatalf("30d/500 should ceil to 2h, got %s", got)
	}

	got = metricstore.DownsampleInterval(time.Hour, 500, true)
	if got != 10*time.Second {
		t.Fatalf("1h/500 should ceil to 10s, got %s", got)
	}

	got = metricstore.DownsampleInterval(1000*24*time.Hour, 10, true)
	if got != 100*24*time.Hour {
		t.Fatalf("ranges beyond the standard table should ceil to whole days, got %s", got)
	}
}

func TestLoadPublicMetricPointsReturnsAllRecentRawSamples(t *testing.T) {
	ctx := context.Background()
	cfg := metricstore.DefaultStoreConfig(metricstore.DriverSQLite, ":memory:")
	cfg.RollupPolicy = metricstore.RollupPolicy{
		RawRetention: metricstore.DefaultRollupRawRetention,
		Tiers:        []metricstore.RollupTier{{Interval: time.Minute, Retention: 10 * time.Hour}},
		Compression:  30,
	}
	store, err := metricstore.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	defer store.Close()

	const metricName = "query.raw"
	if err := store.CreateMetric(ctx, metricstore.Definition{
		Name:          metricName,
		Type:          metricstore.TypeGauge,
		RetentionDays: 1,
	}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	input := []metricstore.Point{
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-9 * time.Minute), Value: 1, Tags: map[string]string{"core": "0"}, Labels: map[string]string{"source": "oldest"}},
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-5 * time.Minute), Value: 2, Tags: map[string]string{"core": "0"}},
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-90 * time.Second), Value: 3, Tags: map[string]string{"core": "0"}},
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-10 * time.Second), Value: 4, Tags: map[string]string{"core": "0"}},
	}
	if err := store.WriteBatch(ctx, input); err != nil {
		t.Fatalf("write raw points: %v", err)
	}

	queryEnd := now.Add(-3 * time.Second)
	got, err := metricstore.QueryMetrics(ctx, metricstore.MetricsQuery{
		Store: store, Mode: metricstore.QuerySeries, Source: metricstore.SourceAuto,
		Entities: metricstore.EntityScope{IDs: []string{"node-a"}},
		Specs:    []metricstore.MetricSpec{{Name: metricName, Aggregations: []metricstore.Aggregation{metricstore.AggAvg}, MaxPoints: 1}},
		Start:    queryEnd.Add(-10 * time.Minute), End: queryEnd, Order: metricstore.OrderAsc,
		Grouping: metricstore.GroupSeries, Rounding: metricstore.RoundCeil, Now: now,
	})
	if err != nil {
		t.Fatalf("load public metric points: %v", err)
	}
	if !got.IsRaw || got.Intervals[metricName] != 0 {
		t.Fatalf("recent raw query was marked downsampled: %#v", got)
	}
	pts := got.Raw[metricName]
	if len(pts) != len(input) {
		t.Fatalf("recent query returned %d points, want all %d: %#v", len(pts), len(input), pts)
	}
	for i, point := range pts {
		if !point.Timestamp.Equal(input[i].Timestamp) || point.Value != input[i].Value {
			t.Fatalf("point %d = %#v, want %#v", i, point, input[i])
		}
	}
	if pts[0].Labels["source"] != "oldest" {
		t.Fatalf("raw point lost labels: %#v", pts[0])
	}
}

func TestPublicMetricUsesRawWindowOnlyForCurrentlyRetainedRange(t *testing.T) {
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	if !metricstore.UsesRawWindow(now.Add(-10*time.Minute), now, now) {
		t.Fatal("exact ten-minute current range should use raw samples")
	}
	delayedEnd := now.Add(-3 * time.Second)
	if !metricstore.UsesRawWindow(delayedEnd.Add(-10*time.Minute), delayedEnd, now) {
		t.Fatal("client-side ten-minute range should tolerate transit delay while it overlaps raw retention")
	}
	cutoff := now.Add(-10 * time.Minute)
	if metricstore.UsesRawWindow(cutoff.Add(-10*time.Minute), cutoff, now) {
		t.Fatal("range ending exactly at the raw cutoff should use rollups")
	}
	historicalEnd := cutoff.Add(-time.Millisecond)
	if metricstore.UsesRawWindow(historicalEnd.Add(-10*time.Minute), historicalEnd, now) {
		t.Fatal("fully historical range should use rollups")
	}
	if metricstore.UsesRawWindow(now.Add(-10*time.Minute-time.Millisecond), now, now) {
		t.Fatal("range longer than ten minutes should use rollups")
	}
}

func TestLoadPublicMetricPointsReturnsOnlyRawAfterRestart(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "metrics.db")
	policy := metricstore.RollupPolicy{
		RawRetention: metricstore.DefaultRollupRawRetention,
		Tiers:        []metricstore.RollupTier{{Interval: time.Minute, Retention: 10 * time.Hour}},
		Compression:  30,
	}
	open := func() *metricstore.Store {
		cfg := metricstore.DefaultStoreConfig(metricstore.DriverSQLite, dsn)
		cfg.RollupPolicy = policy
		store, err := metricstore.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("open metric store: %v", err)
		}
		return store
	}

	const metricName = "query.restart"
	now := time.Now().UTC().Truncate(time.Millisecond)
	store := open()
	if err := store.CreateMetric(ctx, metricstore.Definition{Name: metricName, Type: metricstore.TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	beforeRestart := []metricstore.Point{
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-8 * time.Minute), Value: 1, Tags: map[string]string{"core": "0"}},
		{MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-90 * time.Second), Value: 2, Tags: map[string]string{"core": "0"}},
	}
	if err := store.WriteBatch(ctx, beforeRestart); err != nil {
		t.Fatalf("write pre-restart points: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close pre-restart store: %v", err)
	}

	store = open()
	defer store.Close()
	afterRestart := metricstore.Point{
		MetricName: metricName, EntityID: "node-a", Timestamp: now.Add(-5 * time.Second), Value: 3,
		Tags: map[string]string{"core": "0"}, Labels: map[string]string{"source": "raw"},
	}
	if err := store.Write(ctx, afterRestart); err != nil {
		t.Fatalf("write post-restart point: %v", err)
	}

	got, err := metricstore.QueryMetrics(ctx, metricstore.MetricsQuery{
		Store: store, Mode: metricstore.QuerySeries, Source: metricstore.SourceAuto,
		Entities: metricstore.EntityScope{IDs: []string{"node-a"}},
		Specs:    []metricstore.MetricSpec{{Name: metricName, Aggregations: []metricstore.Aggregation{metricstore.AggAvg}, MaxPoints: 500}},
		Start:    now.Add(-10 * time.Minute), End: now, Order: metricstore.OrderAsc,
		Grouping: metricstore.GroupSeries, Rounding: metricstore.RoundCeil, Now: now,
	})
	if err != nil {
		t.Fatalf("load mixed restart window: %v", err)
	}
	if !got.IsRaw || got.Intervals[metricName] != 0 {
		t.Fatalf("raw query metadata = %#v", got)
	}
	pts := got.Raw[metricName]
	if len(pts) != 1 || pts[0].Value != 3 || pts[0].Labels["source"] != "raw" {
		t.Fatalf("post-restart raw points = %#v", pts)
	}
}
