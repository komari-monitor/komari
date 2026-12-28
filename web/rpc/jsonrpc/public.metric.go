package jsonrpc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/database/tasks"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

const defaultMetricQueryPoints = 500

func init() {
	regPublicMeta("listMetricDefinitions", listMetricDefinitionsHandler, rpc.MethodMeta{
		Summary: "List public metric definitions",
		Returns: "MetricDefinition[]",
	})
	regPublicMeta("queryMetrics", publicQueryMetrics, rpc.MethodMeta{
		Summary: "Query metric points",
		Params: []rpc.ParamMeta{
			{Name: "metric_key", Type: "string", Description: "Metric key name (e.g. cpu.usage)"},
			{Name: "metric_keys", Type: "string[]", Description: "Multiple metric keys"},
			{Name: "entity_id", Type: "string", Description: "Client UUID"},
			{Name: "entity_ids", Type: "string[]", Description: "Multiple client UUIDs"},
			{Name: "hours", Type: "number", Description: "Lookback window in hours"},
			{Name: "start", Type: "string", Description: "RFC3339 start timestamp"},
			{Name: "end", Type: "string", Description: "RFC3339 end timestamp"},
			{Name: "aggregation", Type: "string", Description: "Downsampling aggregation"},
			{Name: "max_points", Type: "integer", Description: "Maximum points per series (default 500)"},
			{Name: "fill_empty", Type: "boolean", Description: "Fill missing buckets with nulls"},
			{Name: "tags", Type: "object", Description: "Tag filter key-value map"},
		},
		Returns: "{ series: MetricSeries[] }",
	})
	regPublicMeta("getPingMetricStats", publicGetPingMetricStats, rpc.MethodMeta{
		Summary: "Get ping metric statistics",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Description: "Client UUID"},
			{Name: "task_id", Type: "integer", Description: "Ping task ID"},
			{Name: "task_ids", Type: "integer[]", Description: "Multiple ping task IDs"},
			{Name: "hours", Type: "number", Description: "Lookback window in hours"},
			{Name: "start", Type: "string", Description: "RFC3339 start timestamp"},
			{Name: "end", Type: "string", Description: "RFC3339 end timestamp"},
			{Name: "max_points", Type: "integer", Description: "Maximum bucket points"},
		},
		Returns: "{ tasks: PingMetricTaskStats[] }",
	})
}

type publicMetricQueryParams struct {
	MetricKey           string            `json:"metric_key"`
	MetricKeys          []string          `json:"metric_keys"`
	Metrics             []string          `json:"metrics"`
	EntityID            string            `json:"entity_id"`
	EntityIDs           []string          `json:"entity_ids"`
	Start               *time.Time        `json:"start"`
	StartTime           *time.Time        `json:"start_time"`
	End                 *time.Time        `json:"end"`
	EndTime             *time.Time        `json:"end_time"`
	Hours               float64           `json:"hours"`
	Tags                map[string]string `json:"tags"`
	FillEmpty           *bool             `json:"fill_empty"`
	MaxPoints           int               `json:"max_points"`
	MaxPointsByMetric   map[string]int    `json:"max_points_by_metric"`
	PointsByMetric      map[string]int    `json:"points_by_metric"`
	Aggregation         string            `json:"aggregation"`
	Algorithm           string            `json:"algorithm"`
	AggregationByMetric map[string]string `json:"aggregation_by_metric"`
	AlgorithmByMetric   map[string]string `json:"algorithm_by_metric"`
}

type publicMetricPoint struct {
	entityID string
	Time     time.Time         `json:"time"`
	Value    *float64          `json:"value"`
	Count    int               `json:"count,omitempty"`
	Tags     map[string]string `json:"tags,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

type publicMetricSeries struct {
	MetricKey           string              `json:"metric_key"`
	EntityID            string              `json:"entity_id"`
	Type                string              `json:"type,omitempty"`
	Unit                string              `json:"unit,omitempty"`
	RetentionDays       int                 `json:"retention_days,omitempty"`
	Tags                map[string]string   `json:"tags,omitempty"`
	Downsampled         bool                `json:"downsampled"`
	DownsampleAlgorithm string              `json:"downsample_algorithm,omitempty"`
	FillEmpty           bool                `json:"fill_empty,omitempty"`
	MaxPoints           int                 `json:"max_points,omitempty"`
	IntervalSeconds     float64             `json:"interval_seconds,omitempty"`
	Count               int                 `json:"count"`
	Points              []publicMetricPoint `json:"points"`
}

type publicPingMetricStatsParams struct {
	UUID      string     `json:"uuid"`
	EntityID  string     `json:"entity_id"`
	EntityIDs []string   `json:"entity_ids"`
	TaskID    any        `json:"task_id"`
	TaskIDs   []any      `json:"task_ids"`
	Start     *time.Time `json:"start"`
	StartTime *time.Time `json:"start_time"`
	End       *time.Time `json:"end"`
	EndTime   *time.Time `json:"end_time"`
	Hours     float64    `json:"hours"`
	MaxPoints int        `json:"max_points"`
}

type publicPingMetricTaskStats struct {
	EntityID        string            `json:"entity_id"`
	TaskID          string            `json:"task_id"`
	Name            string            `json:"name,omitempty"`
	Type            string            `json:"type,omitempty"`
	Interval        int               `json:"interval,omitempty"`
	Tags            map[string]string `json:"tags,omitempty"`
	Total           int               `json:"total"`
	Valid           int               `json:"valid"`
	Loss            float64           `json:"loss"`
	LossApproximate bool              `json:"loss_approximate,omitempty"`
	Min             *float64          `json:"min,omitempty"`
	Max             *float64          `json:"max,omitempty"`
	Avg             *float64          `json:"avg,omitempty"`
	Latest          *float64          `json:"latest,omitempty"`
	P50             *float64          `json:"p50,omitempty"`
	P99             *float64          `json:"p99,omitempty"`
	StdDev          *float64          `json:"stddev,omitempty"`
	P99P50Ratio     float64           `json:"p99_p50_ratio"`
}

type publicPingMetricStatsResponse struct {
	Start           time.Time                   `json:"start"`
	End             time.Time                   `json:"end"`
	IntervalSeconds float64                     `json:"interval_seconds,omitempty"`
	Stats           []publicPingMetricTaskStats `json:"stats"`
	Count           int                         `json:"count"`
}

func resolveTimeWindow(startP, startTimeP, endP, endTimeP *time.Time, hours float64, now time.Time) (time.Time, time.Time, *rpc.JsonRpcError) {
	pick := func(a, b *time.Time, fallback time.Time) time.Time {
		if a != nil {
			return a.UTC()
		}
		if b != nil {
			return b.UTC()
		}
		return fallback.UTC()
	}
	end := pick(endP, endTimeP, now)
	dur := 4 * time.Hour
	if hours > 0 {
		dur = time.Duration(hours * float64(time.Hour))
	}
	start := pick(startP, startTimeP, end.Add(-dur))
	if !end.After(start) {
		return time.Time{}, time.Time{}, rpc.MakeError(rpc.InvalidParams, "end must be after start", nil)
	}
	return start, end, nil
}

func publicQueryMetrics(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params publicMetricQueryParams
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	metricKeys := normalizeStringList(params.MetricKeys, params.Metrics, []string{params.MetricKey})
	if len(metricKeys) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "metric_keys is required", nil)
	}
	queryNow := time.Now().UTC()
	start, end, rpcErr := resolveTimeWindow(params.Start, params.StartTime, params.End, params.EndTime, params.Hours, queryNow)
	if rpcErr != nil {
		return nil, rpcErr
	}
	entityIDs, rpcErr := publicMetricEntityIDs(ctx, normalizeStringList(params.EntityIDs, []string{params.EntityID}))
	if rpcErr != nil {
		return nil, rpcErr
	}
	store := metricstore.GetStore()
	if store == nil {
		return nil, rpc.MakeError(rpc.InternalError, "metric store not initialized", nil)
	}

	type loadSpec struct {
		key       string
		agg       metricstore.Aggregation
		maxPoints int
		interval  time.Duration
	}
	specs := make([]loadSpec, 0, len(metricKeys))
	querySpecs := make([]metricstore.MetricSpec, 0, len(metricKeys))
	for _, key := range metricKeys {
		mp := params.MaxPoints
		if mp == 0 {
			mp = defaultMetricQueryPoints
		}
		if v, ok := params.PointsByMetric[key]; ok {
			mp = v
		}
		if v, ok := params.MaxPointsByMetric[key]; ok {
			mp = v
		}
		if mp <= 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, fmt.Sprintf("max points for %s must be a positive integer", key), nil)
		}
		agg := resolveMetricAggregation(key, params)
		specs = append(specs, loadSpec{key: key, agg: agg, maxPoints: mp})
		querySpecs = append(querySpecs, metricstore.MetricSpec{Name: key, Aggregations: []metricstore.Aggregation{agg}, MaxPoints: mp})
	}

	fillEmpty := params.FillEmpty != nil && *params.FillEmpty
	proj := metricstore.ProjectionFull
	if fillEmpty {
		proj = metricstore.ProjectionChart
	}
	loaded, err := metricstore.QueryMetrics(ctx, metricstore.MetricsQuery{
		Projection: proj, Store: store, Mode: metricstore.QuerySeries, Source: metricstore.SourceAuto,
		Entities: metricstore.EntityScope{IDs: entityIDs}, Specs: querySpecs,
		Start: start, End: end, Tags: params.Tags, Order: metricstore.OrderAsc,
		Grouping: metricstore.GroupSeries, Rounding: metricstore.RoundCeil,
		Fill: metricstore.FillPolicy{Gaps: fillEmpty, PingNegativeAsNull: fillEmpty}, AllowMissing: true, Now: queryNow,
	})
	if err != nil {
		code := rpc.InternalError
		if errors.Is(err, metricstore.ErrInvalidArgument) || errors.Is(err, metricstore.ErrNotFound) {
			code = rpc.InvalidParams
		}
		return nil, rpc.MakeError(code, "Failed to query metrics: "+err.Error(), nil)
	}
	for i := range specs {
		if _, ok := loaded.Definitions[specs[i].key]; !ok {
			return nil, rpc.MakeError(rpc.InvalidParams, "unknown metric key: "+specs[i].key, nil)
		}
		specs[i].interval = loaded.Intervals[specs[i].key]
	}

	filledByMetric := make(map[string][]metricstore.MetricSeries)
	for _, fs := range loaded.Filled {
		filledByMetric[fs.MetricName] = append(filledByMetric[fs.MetricName], fs)
	}

	series := make([]publicMetricSeries, 0, len(metricKeys)*max(1, len(entityIDs)))
	for _, spec := range specs {
		def := loaded.Definitions[spec.key]
		base := publicMetricSeries{
			MetricKey: spec.key, Type: string(def.Type), Unit: def.Unit,
			RetentionDays: def.RetentionDays, Tags: params.Tags,
			FillEmpty: fillEmpty, MaxPoints: spec.maxPoints, Downsampled: !loaded.IsRaw,
		}
		if !loaded.IsRaw {
			base.DownsampleAlgorithm = string(spec.agg)
			base.IntervalSeconds = spec.interval.Seconds()
		}

		byEntity := make(map[string][]publicMetricSeries, len(entityIDs))
		if fillEmpty {
			for _, fs := range filledByMetric[spec.key] {
				if !loaded.IsRaw && fs.Aggregation != spec.agg {
					continue
				}
				s := publicMetricSeriesFromCore(base, fs)
				byEntity[s.EntityID] = append(byEntity[s.EntityID], s)
			}
		} else {
			if loaded.IsRaw {
				for _, pt := range loaded.Raw[spec.key] {
					base.Points = append(base.Points, publicMetricPoint{
						entityID: pt.EntityID, Time: pt.Timestamp.UTC(), Value: publicMetricValue(pt.Value),
						Count: 1, Tags: pt.Tags, Labels: pt.Labels,
					})
				}
			} else {
				for _, pt := range loaded.Values[spec.key][spec.agg] {
					base.Points = append(base.Points, publicMetricPoint{
						entityID: pt.EntityID, Time: pt.Bucket.UTC(), Value: publicMetricValue(pt.Value),
						Count: pt.Count, Tags: pt.Tags,
					})
				}
			}
			for _, split := range splitPublicMetricSeries(base) {
				if split.EntityID != "" {
					byEntity[split.EntityID] = append(byEntity[split.EntityID], split)
				}
			}
		}

		for _, eid := range entityIDs {
			list := byEntity[eid]
			if len(list) == 0 {
				empty := base
				empty.EntityID, empty.Count, empty.Points = eid, 0, nil
				if fillEmpty {
					empty = adaptiveFillPublicMetricSeries(empty, start, end)
				}
				list = []publicMetricSeries{empty}
			}
			series = append(series, list...)
		}
	}

	return map[string]any{
		"start": start.UTC(), "end": end.UTC(),
		"server_downsample_default": true, "default_points": defaultMetricQueryPoints,
		"series": series, "count": len(series),
	}, nil
}

func publicGetPingMetricStats(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params publicPingMetricStatsParams
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	now := time.Now().UTC()
	start, end, rpcErr := resolveTimeWindow(params.Start, params.StartTime, params.End, params.EndTime, params.Hours, now)
	if rpcErr != nil {
		return nil, rpcErr
	}
	entityIDs, rpcErr := publicMetricEntityIDs(ctx, normalizeStringList(params.EntityIDs, []string{firstNonEmpty(params.EntityID, params.UUID)}))
	if rpcErr != nil {
		return nil, rpcErr
	}
	if len(entityIDs) == 0 {
		return publicPingMetricStatsResponse{Start: start.UTC(), End: end.UTC(), Stats: []publicPingMetricTaskStats{}}, nil
	}
	store := metricstore.GetStore()
	if store == nil {
		return nil, rpc.MakeError(rpc.InternalError, "metric store not initialized", nil)
	}
	taskList, err := tasks.GetAllPingTasks()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping tasks: "+err.Error(), nil)
	}
	taskMap := make(map[string]models.PingTask, len(taskList))
	for _, t := range taskList {
		taskMap[strconv.FormatUint(uint64(t.Id), 10)] = t
	}
	taskFilter := normalizePingMetricTaskIDs(params.TaskID, params.TaskIDs)

	maxPoints := params.MaxPoints
	if maxPoints <= 0 {
		maxPoints = defaultMetricQueryPoints
	}
	loaded, err := metricstore.QueryMetrics(ctx, metricstore.MetricsQuery{
		Store: store, Mode: metricstore.QuerySeries, Source: metricstore.SourceRollup,
		Specs: []metricstore.MetricSpec{
			{Name: metricstore.MetricPingLatency, Aggregations: []metricstore.Aggregation{
				metricstore.AggAvg, metricstore.AggMin, metricstore.AggMax, metricstore.AggLast,
				metricstore.AggP50, metricstore.AggP99, metricstore.AggStdDev,
			}, MaxPoints: maxPoints},
			{Name: metricstore.MetricPingLoss, Aggregations: []metricstore.Aggregation{metricstore.AggAvg}, MaxPoints: maxPoints},
		},
		Entities: metricstore.EntityScope{IDs: entityIDs}, Start: start, End: end, Order: metricstore.OrderAsc,
		Grouping: metricstore.GroupSeries, Rounding: metricstore.RoundCeil, AllowMissing: true, Now: now,
	})
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to query ping stats: "+err.Error(), nil)
	}

	groupsByEntity := buildPingMetricGroups(loaded.Values[metricstore.MetricPingLatency], loaded.Values[metricstore.MetricPingLoss][metricstore.AggAvg])
	stats := make([]publicPingMetricTaskStats, 0)
	for _, eid := range entityIDs {
		stats = append(stats, publicPingStatsFromAggregateGroups(eid, groupsByEntity[eid], taskMap, taskFilter)...)
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].EntityID != stats[j].EntityID {
			return stats[i].EntityID < stats[j].EntityID
		}
		return stats[i].TaskID < stats[j].TaskID
	})
	return publicPingMetricStatsResponse{
		Start: start.UTC(), End: end.UTC(),
		IntervalSeconds: loaded.Intervals[metricstore.MetricPingLatency].Seconds(),
		Stats:           stats, Count: len(stats),
	}, nil
}

type publicPingMetricAggregateGroups struct {
	Avg, Min, Max, Last, P50, P99, StdDev, Loss map[string][]metricstore.AggregatePoint
	LossAvailable                               bool
}

func buildPingMetricGroups(latency map[metricstore.Aggregation][]metricstore.AggregatePoint, lossPts []metricstore.AggregatePoint) map[string]publicPingMetricAggregateGroups {
	group := func(pts []metricstore.AggregatePoint) map[string]map[string][]metricstore.AggregatePoint {
		out := make(map[string]map[string][]metricstore.AggregatePoint)
		for _, pt := range pts {
			tid := strings.TrimSpace(pt.Tags["task_id"])
			if tid == "" {
				continue
			}
			if out[pt.EntityID] == nil {
				out[pt.EntityID] = make(map[string][]metricstore.AggregatePoint)
			}
			out[pt.EntityID][tid] = append(out[pt.EntityID][tid], pt)
		}
		return out
	}
	avg, minimum, maximum := group(latency[metricstore.AggAvg]), group(latency[metricstore.AggMin]), group(latency[metricstore.AggMax])
	last, p50, p99, stddev, loss := group(latency[metricstore.AggLast]), group(latency[metricstore.AggP50]), group(latency[metricstore.AggP99]), group(latency[metricstore.AggStdDev]), group(lossPts)

	entities := make(map[string]struct{})
	for _, m := range []map[string]map[string][]metricstore.AggregatePoint{avg, minimum, maximum, last, p50, p99, stddev, loss} {
		for eid := range m {
			entities[eid] = struct{}{}
		}
	}
	res := make(map[string]publicPingMetricAggregateGroups, len(entities))
	for eid := range entities {
		el := loss[eid]
		hasLoss := false
		for _, pts := range el {
			for _, pt := range pts {
				if pt.Count > 0 {
					hasLoss = true
					break
				}
			}
		}
		res[eid] = publicPingMetricAggregateGroups{
			Avg: avg[eid], Min: minimum[eid], Max: maximum[eid], Last: last[eid],
			P50: p50[eid], P99: p99[eid], StdDev: stddev[eid], Loss: el, LossAvailable: hasLoss,
		}
	}
	return res
}

func publicPingStatsFromAggregateGroups(entityID string, g publicPingMetricAggregateGroups, taskMap map[string]models.PingTask, filter map[string]bool) []publicPingMetricTaskStats {
	taskIDs := make(map[string]struct{})
	for _, m := range []map[string][]metricstore.AggregatePoint{g.Avg, g.Min, g.Max, g.Last, g.P50, g.P99, g.StdDev, g.Loss} {
		for tid := range m {
			taskIDs[tid] = struct{}{}
		}
	}
	out := make([]publicPingMetricTaskStats, 0, len(taskIDs))
	for tid := range taskIDs {
		if len(filter) > 0 && !filter[tid] {
			continue
		}
		total := sumPointCount(g.Avg[tid])
		if total == 0 {
			total = sumPointCount(g.Loss[tid])
		}
		if total == 0 {
			continue
		}
		lossRate, valid, approx := computePingLoss(g.Avg[tid], g.Loss[tid], total, g.LossAvailable)
		avg := weightedAvg(g.Avg[tid], true)
		p50 := weightedAvg(g.P50[tid], true)
		p99 := weightedAvg(g.P99[tid], true)
		stddev := pooledPingStdDev(g.Avg[tid], g.StdDev[tid])
		latest := latestPositive(g.Last[tid])
		if latest == nil {
			latest = latestPositive(g.Avg[tid])
		}
		stat := publicPingMetricTaskStats{
			EntityID: entityID, TaskID: tid, Tags: map[string]string{"task_id": tid},
			Total: total, Valid: valid, Loss: lossRate, LossApproximate: approx,
			Min: positiveExtremum(g.Min[tid], false), Max: positiveExtremum(g.Max[tid], true),
			Avg: avg, Latest: latest, P50: p50, P99: p99, StdDev: stddev,
		}
		if task, ok := taskMap[tid]; ok {
			stat.Name, stat.Type, stat.Interval = task.Name, task.Type, task.Interval
		}
		if p50 != nil && p99 != nil && *p50 > 0 && *p99 >= *p50 {
			stat.P99P50Ratio = (*p99 - *p50) / max(min(*p50, 50.0), 10.0)
		}
		out = append(out, stat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out
}

func splitPublicMetricSeries(base publicMetricSeries) []publicMetricSeries {
	if len(base.Points) == 0 {
		base.Count = 0
		return []publicMetricSeries{base}
	}
	type grp struct {
		entityID, tagsKey string
		tags              map[string]string
		points            []publicMetricPoint
	}
	groups := make(map[string]*grp)
	var order []string
	for _, pt := range base.Points {
		eid := base.EntityID
		if pt.entityID != "" {
			eid = pt.entityID
		}
		tagsKey := publicMetricTagsKey(pt.Tags)
		k := eid + "\x00" + tagsKey
		g := groups[k]
		if g == nil {
			var cloned map[string]string
			if len(pt.Tags) > 0 {
				cloned = maps.Clone(pt.Tags)
			}
			g = &grp{entityID: eid, tagsKey: tagsKey, tags: cloned}
			groups[k] = g
			order = append(order, k)
		}
		g.points = append(g.points, pt)
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := groups[order[i]], groups[order[j]]
		if a.entityID != b.entityID {
			return a.entityID < b.entityID
		}
		return a.tagsKey < b.tagsKey
	})
	out := make([]publicMetricSeries, len(order))
	for i, k := range order {
		g := groups[k]
		item := base
		item.EntityID, item.Tags, item.Points, item.Count = g.entityID, g.tags, g.points, len(g.points)
		out[i] = item
	}
	return out
}

func publicMetricTagsKey(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(tags[k])
		b.WriteByte(0)
	}
	return b.String()
}

func adaptiveFillPublicMetricSeries(series publicMetricSeries, start, end time.Time) publicMetricSeries {
	core := metricstore.MetricSeries{
		MetricName: series.MetricKey, EntityID: series.EntityID, Tags: series.Tags,
		Interval: time.Duration(series.IntervalSeconds * float64(time.Second)),
		Points:   make([]metricstore.MetricValue, len(series.Points)),
	}
	for i, pt := range series.Points {
		core.Points[i] = metricstore.MetricValue{Time: pt.Time, Value: pt.Value, Count: pt.Count, Tags: pt.Tags, Labels: pt.Labels}
	}
	return publicMetricSeriesFromCore(series, metricstore.FillMetricSeries(core, start, end))
}

func publicMetricSeriesFromCore(base publicMetricSeries, ser metricstore.MetricSeries) publicMetricSeries {
	base.EntityID, base.Tags, base.IntervalSeconds = ser.EntityID, ser.Tags, ser.Interval.Seconds()
	base.Points = make([]publicMetricPoint, len(ser.Points))
	for i, pt := range ser.Points {
		base.Points[i] = publicMetricPoint{
			entityID: ser.EntityID, Time: pt.Time.UTC(), Value: pt.Value,
			Count: pt.Count, Tags: pt.Tags, Labels: pt.Labels,
		}
	}
	base.Count = len(base.Points)
	return base
}

func publicMetricEntityIDs(ctx context.Context, requested []string) ([]string, *rpc.JsonRpcError) {
	allClients, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve client information: "+err.Error(), nil)
	}
	isLogin := isLoginFromCtx(ctx)
	hidden := make(map[string]bool, len(allClients))
	var allVisible []string
	for _, c := range allClients {
		if c.Hidden {
			hidden[c.UUID] = true
			if !isLogin {
				continue
			}
		}
		allVisible = append(allVisible, c.UUID)
	}
	if len(requested) == 0 {
		return allVisible, nil
	}
	out := make([]string, 0, len(requested))
	for _, id := range requested {
		if !hidden[id] || isLogin {
			out = append(out, id)
		}
	}
	return out, nil
}

func normalizeStringList(groups ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, g := range groups {
		for _, item := range g {
			if item = strings.TrimSpace(item); item != "" {
				if _, dup := seen[item]; !dup {
					seen[item] = struct{}{}
					out = append(out, item)
				}
			}
		}
	}
	return out
}

func resolveMetricAggregation(key string, p publicMetricQueryParams) metricstore.Aggregation {
	raw := firstNonEmpty(p.AggregationByMetric[key], p.AlgorithmByMetric[key], p.Aggregation, p.Algorithm)
	switch strings.ToLower(raw) {
	case "", "average", "mean":
		return metricstore.AggAvg
	case "std_dev", "stddev_pop", "std_dev_pop":
		return metricstore.AggStdDev
	default:
		return metricstore.Aggregation(strings.ToLower(raw))
	}
}

func normalizePingMetricTaskIDs(single any, list []any) map[string]bool {
	out := make(map[string]bool)
	add := func(v any) {
		switch x := v.(type) {
		case nil:
		case float64:
			out[strconv.FormatInt(int64(x), 10)] = true
		default:
			if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
				out[s] = true
			}
		}
	}
	add(single)
	for _, v := range list {
		add(v)
	}
	return out
}

func sumPointCount(pts []metricstore.AggregatePoint) int {
	total := 0
	for _, p := range pts {
		total += p.Count
	}
	return total
}

func computePingLoss(latPts, lossPts []metricstore.AggregatePoint, total int, hasLoss bool) (float64, int, bool) {
	if total <= 0 {
		return 0, 0, !hasLoss
	}
	if hasLoss {
		lossCount := 0.0
		for _, p := range lossPts {
			if p.Count > 0 {
				lossCount += max(0.0, min(1.0, p.Value)) * float64(p.Count)
			}
		}
		lost := min(int(math.Round(lossCount)), total)
		return lossCount / float64(total) * 100, total - lost, false
	}
	lost, valid := 0, 0
	for _, p := range latPts {
		if p.Count <= 0 {
			continue
		}
		if p.Value < 0 {
			lost += p.Count
		} else {
			valid += p.Count
		}
	}
	return float64(lost) / float64(total) * 100, valid, true
}

func weightedAvg(pts []metricstore.AggregatePoint, skipNeg bool) *float64 {
	sum, count := 0.0, 0
	for _, p := range pts {
		weight := p.ValidCount()
		if weight <= 0 || (skipNeg && p.Value < 0) {
			continue
		}
		sum += p.Value * float64(weight)
		count += weight
	}
	if count == 0 {
		return nil
	}
	v := sum / float64(count)
	return &v
}

// Combine population variances with the between-bucket mean differences.
func pooledPingStdDev(means, deviations []metricstore.AggregatePoint) *float64 {
	type bucketKey struct {
		bucket time.Time
		series string
	}
	key := func(p metricstore.AggregatePoint) bucketKey {
		id := p.SeriesIdentity
		if id == nil {
			id = metricstore.NewSeriesIdentity(p.EntityID, p.Tags)
		}
		return bucketKey{p.Bucket, id.Key()}
	}
	byBucket := make(map[bucketKey]metricstore.AggregatePoint, len(means))
	for _, p := range means {
		byBucket[key(p)] = p
	}
	var count, mean, m2 float64
	for _, p := range deviations {
		n := float64(p.ValidCount())
		if n <= 0 {
			continue
		}
		mp, ok := byBucket[key(p)]
		if !ok || mp.ValidCount() != p.ValidCount() || mp.Value < 0 || p.Value < 0 {
			return nil
		}
		delta := mp.Value - mean
		nextCount := count + n
		m2 += n*p.Value*p.Value + delta*delta*count*n/nextCount
		mean += delta * n / nextCount
		count = nextCount
	}
	if count == 0 {
		return nil
	}
	v := math.Sqrt(max(0.0, m2/count))
	return &v
}

func positiveExtremum(pts []metricstore.AggregatePoint, findMax bool) *float64 {
	var out *float64
	for _, p := range pts {
		if p.Count <= 0 || p.Value < 0 {
			continue
		}
		if out == nil || (findMax && p.Value > *out) || (!findMax && p.Value < *out) {
			v := p.Value
			out = &v
		}
	}
	return out
}

func latestPositive(pts []metricstore.AggregatePoint) *float64 {
	var out *float64
	var latest time.Time
	for _, p := range pts {
		if p.Count <= 0 || p.Value < 0 {
			continue
		}
		if out == nil || p.Bucket.After(latest) {
			v := p.Value
			out, latest = &v, p.Bucket
		}
	}
	return out
}

func publicMetricValue(v float64) *float64 { return &v }

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
