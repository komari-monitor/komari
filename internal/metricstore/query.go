package metricstore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

type QueryMode string

const (
	QueryPoints       QueryMode = "points"
	QuerySeries       QueryMode = "series"
	QueryLatestBefore QueryMode = "latest_before"
)

type QuerySource string

const (
	SourceAuto   QuerySource = "auto"
	SourceRaw    QuerySource = "raw"
	SourceRollup QuerySource = "rollup"
)

type QueryGrouping string

const (
	GroupMerged QueryGrouping = "merged"
	GroupEntity QueryGrouping = "entity"
	GroupSeries QueryGrouping = "series"
)

type IntervalRounding string

const (
	RoundFloor IntervalRounding = "floor"
	RoundCeil  IntervalRounding = "ceil"
)

type QueryProjection string

const (
	ProjectionFull  QueryProjection = "full"
	ProjectionChart QueryProjection = "chart"
)

type EntityScope struct {
	All bool
	IDs []string
}

type MetricSpec struct {
	Name         string
	Aggregations []Aggregation
	Interval     time.Duration
	MaxPoints    int
}

type PointBudget struct {
	Total     int
	PerSeries int
}

type FillPolicy struct {
	Gaps               bool
	PingNegativeAsNull bool
}

type MetricsQuery struct {
	OmitTags           bool
	OmitLabels         bool
	CompactDefinitions bool
	Projection         QueryProjection
	Store              *Store
	Mode               QueryMode
	Source             QuerySource
	Entities           EntityScope
	Specs              []MetricSpec
	Start, End         time.Time
	Tags               map[string]string
	Order              Order
	Grouping           QueryGrouping
	Budget             PointBudget
	Rounding           IntervalRounding
	Fill               FillPolicy
	AllowMissing       bool
	Now                time.Time
}

type MetricsResult struct {
	Definitions map[string]Definition
	Raw         map[string][]Point
	Values      map[string]map[Aggregation][]AggregatePoint
	Intervals   map[string]time.Duration
	IsRaw       bool
	Filled      []MetricSeries
	Latest      map[string]map[string]Point
}

type MetricSeries struct {
	MetricName, EntityID string
	Aggregation          Aggregation
	Tags                 map[string]string
	Interval             time.Duration
	Points               []MetricValue
}

type MetricValue struct {
	Time         time.Time
	Value        *float64
	Count        int
	Tags, Labels map[string]string
}

func UsesRawWindow(start, end, now time.Time) bool {
	return end.Sub(start) <= DefaultRollupRawRetention && end.After(now.Add(-DefaultRollupRawRetention))
}

func QueryMetrics(ctx context.Context, req MetricsQuery) (MetricsResult, error) {
	if ctx == nil {
		return MetricsResult{}, fmt.Errorf("%w: context is required", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return MetricsResult{}, err
	}
	res := MetricsResult{
		Definitions: map[string]Definition{},
		Raw:         map[string][]Point{},
		Values:      map[string]map[Aggregation][]AggregatePoint{},
		Intervals:   map[string]time.Duration{},
		Latest:      map[string]map[string]Point{},
	}
	if req.Mode == "" {
		req.Mode = QuerySeries
	}
	if req.Source == "" {
		req.Source = SourceAuto
	}
	if req.Grouping == "" {
		req.Grouping = GroupMerged
	}
	if req.Order == "" {
		req.Order = OrderAsc
	}
	if req.Rounding == "" {
		req.Rounding = RoundFloor
	}
	if err := validateMetricsQuery(req); err != nil {
		return res, err
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	req.Start, req.End = req.Start.UTC(), req.End.UTC()
	req.Entities.IDs = uniqueStrings(req.Entities.IDs)

	s := req.Store
	if s == nil {
		s = GetStore()
	}
	if s == nil {
		return res, fmt.Errorf("metric store not enabled")
	}

	names := make([]string, len(req.Specs))
	for i, spec := range req.Specs {
		names[i] = spec.Name
	}
	loadDefs := func() (map[string]Definition, error) {
		if req.CompactDefinitions {
			return s.GetMetricsCompact(ctx, names)
		}
		return s.GetMetrics(ctx, names)
	}
	checkDefs := func(defs map[string]Definition) error {
		if req.AllowMissing {
			return nil
		}
		for _, name := range names {
			if _, ok := defs[name]; !ok {
				return fmt.Errorf("%w: metric %q", ErrNotFound, name)
			}
		}
		return nil
	}

	if !req.Entities.All && len(req.Entities.IDs) == 0 {
		defs, err := loadDefs()
		if err != nil {
			return res, err
		}
		res.Definitions = defs
		return res, checkDefs(defs)
	}

	res.IsRaw = req.Source == SourceRaw || (req.Source == SourceAuto && (req.Mode == QueryPoints || UsesRawWindow(req.Start, req.End, now)))

	if req.Mode == QueryLatestBefore {
		defs, err := loadDefs()
		if err != nil {
			return res, err
		}
		res.Definitions = defs
		if err := checkDefs(defs); err != nil {
			return res, err
		}
		for _, name := range names {
			if _, ok := defs[name]; !ok {
				continue
			}
			for _, id := range req.Entities.IDs {
				if err := ctx.Err(); err != nil {
					return res, err
				}
				pt, ok, err := s.LatestBefore(ctx, name, id, req.End)
				if err != nil {
					return res, err
				}
				if ok {
					if res.Latest[name] == nil {
						res.Latest[name] = map[string]Point{}
					}
					res.Latest[name][id] = pt
				}
			}
		}
		return res, ctx.Err()
	}

	wantFill := req.Fill.Gaps || req.Fill.PingNegativeAsNull
	if res.IsRaw {
		defs, err := loadDefs()
		if err != nil {
			return res, err
		}
		res.Definitions = defs
		if err := checkDefs(defs); err != nil {
			return res, err
		}
		known := make([]string, 0, len(names))
		for _, name := range names {
			if _, ok := defs[name]; ok {
				known = append(known, name)
				res.Intervals[name] = 0
			}
		}
		if len(known) > 0 {
			res.Raw, err = s.QueryBatch(ctx, BatchQuery{
				MetricNames: known, EntityIDs: req.Entities.IDs, Start: req.Start, End: req.End,
				Tags: req.Tags, Order: req.Order, OmitTags: req.OmitTags, OmitLabels: req.OmitLabels,
				IncludeSeriesIdentity: wantFill,
			})
			if err != nil {
				return res, err
			}
		}
	} else {
		entityCount := max(1, len(req.Entities.IDs))
		if req.Entities.All && needsTotalEntityCount(req) {
			if c, err := s.CountEntities(ctx, names); err != nil {
				return res, err
			} else if c > 0 {
				entityCount = c
			}
		}
		specs := make([]BatchSeriesSpec, 0, len(req.Specs))
		for _, spec := range req.Specs {
			interval := spec.Interval
			if interval == 0 {
				pts := spec.MaxPoints
				if pts == 0 {
					pts = req.Budget.PerSeries
				}
				if pts == 0 {
					pts = 500
				}
				if pts == 500 && spec.MaxPoints == 0 && req.Budget.PerSeries == 0 && req.Budget.Total == -1 {
					pts = -1
				}
				interval = time.Second
				if pts != -1 {
					if req.Budget.Total > 0 {
						pts = min(pts, max(1, req.Budget.Total/entityCount))
					}
					interval = DownsampleInterval(req.End.Sub(req.Start), pts, req.Rounding == RoundCeil)
				}
				interval = max(time.Second, s.CompatibleSeriesInterval(req.Start, now, interval))
			}
			aggs := spec.Aggregations
			if len(aggs) == 0 {
				aggs = []Aggregation{AggAvg}
			}
			specs = append(specs, BatchSeriesSpec{
				MetricName: spec.Name, Aggregations: aggs, Interval: interval,
				PreserveSeries: req.Grouping == GroupSeries, GroupByEntity: req.Grouping == GroupEntity,
			})
			res.Intervals[spec.Name] = interval
		}
		batch, err := s.SeriesBatch(ctx, BatchSeriesQuery{
			Specs: specs, EntityIDs: req.Entities.IDs, Start: req.Start, End: req.End,
			Tags: req.Tags, Order: req.Order, OmitTags: req.OmitTags, CompactDefinitions: req.CompactDefinitions,
			IncludeSeriesIdentity: wantFill,
		}, now)
		if err != nil {
			return res, err
		}
		res.Definitions, res.Values = batch.Definitions, batch.Values
		if err := checkDefs(batch.Definitions); err != nil {
			return res, err
		}
		for _, name := range names {
			if _, ok := batch.Definitions[name]; !ok {
				delete(res.Intervals, name)
				delete(res.Values, name)
			}
		}
	}

	if wantFill {
		filled, err := buildQuerySeries(ctx, req, res, req.Projection == ProjectionChart)
		if err != nil {
			return res, err
		}
		res.Filled = filled
		if req.Projection == ProjectionChart {
			res.Raw, res.Values = nil, nil
		}
	}
	return res, ctx.Err()
}

func needsTotalEntityCount(req MetricsQuery) bool {
	if req.Budget.Total <= 0 {
		return false
	}
	for _, spec := range req.Specs {
		if spec.Interval != 0 {
			continue
		}
		pts := spec.MaxPoints
		if pts == 0 {
			pts = req.Budget.PerSeries
		}
		if pts != -1 {
			return true
		}
	}
	return false
}

func validateMetricsQuery(req MetricsQuery) error {
	inv := func(msg string) error { return fmt.Errorf("%w: %s", ErrInvalidArgument, msg) }
	if req.OmitTags && (req.Fill.Gaps || req.Fill.PingNegativeAsNull) {
		return inv("omitting tags with filled output is unsupported")
	}
	if req.Mode == QueryLatestBefore && (req.OmitTags || req.OmitLabels) {
		return inv("latest-before output omissions are unsupported")
	}
	if req.Mode != QueryPoints && req.Mode != QuerySeries && req.Mode != QueryLatestBefore {
		return inv("unsupported query mode")
	}
	if req.Source != SourceAuto && req.Source != SourceRaw && req.Source != SourceRollup {
		return inv("unsupported query source")
	}
	if req.Grouping != GroupMerged && req.Grouping != GroupEntity && req.Grouping != GroupSeries {
		return inv("unsupported query grouping")
	}
	if req.Projection != "" && req.Projection != ProjectionFull && req.Projection != ProjectionChart {
		return inv("unsupported query projection")
	}
	if req.Projection == ProjectionChart && (req.Mode == QueryLatestBefore || (!req.Fill.Gaps && !req.Fill.PingNegativeAsNull)) {
		return inv("chart projection requires fill and does not support latest-before")
	}
	if req.Rounding != RoundFloor && req.Rounding != RoundCeil {
		return inv("unsupported interval rounding")
	}
	if req.Order != OrderAsc && req.Order != OrderDesc {
		return inv("unsupported query order")
	}
	if req.Entities.All && len(req.Entities.IDs) > 0 {
		return inv("all entities and explicit IDs are mutually exclusive")
	}
	for _, id := range req.Entities.IDs {
		if strings.TrimSpace(id) == "" {
			return inv("entity ID cannot be empty")
		}
	}
	if req.End.IsZero() || (req.Mode != QueryLatestBefore && (req.Start.IsZero() || req.End.Before(req.Start))) {
		return inv("valid start and end times are required")
	}
	if req.Mode == QueryLatestBefore && (len(req.Tags) > 0 || req.Source != SourceAuto || req.Entities.All) {
		return inv("latest-before requires auto source, explicit entity IDs, and no tag filters")
	}
	if req.Mode == QueryPoints && req.Source == SourceRollup {
		return inv("points mode requires raw or auto source")
	}
	if req.Budget.Total < -1 || req.Budget.PerSeries < -1 || len(req.Specs) == 0 {
		return inv("invalid budget or empty specs")
	}
	seen := map[string]bool{}
	for _, spec := range req.Specs {
		if strings.TrimSpace(spec.Name) == "" || seen[spec.Name] || spec.Interval < 0 || spec.MaxPoints < -1 {
			return inv("invalid metric spec")
		}
		seen[spec.Name] = true
		for _, agg := range spec.Aggregations {
			if err := validateAggregation(agg); err != nil {
				return err
			}
		}
	}
	return nil
}

func uniqueStrings(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func querySeriesKey(entity string, tags map[string]string, id *SeriesIdentity) string {
	if k := id.Key(); k != "" {
		return k
	}
	return NewSeriesIdentity(entity, tags).Key()
}

func buildQuerySeries(ctx context.Context, req MetricsQuery, result MetricsResult, detach bool) ([]MetricSeries, error) {
	out := []MetricSeries{}
	for _, spec := range req.Specs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := result.Definitions[spec.Name]; !ok {
			continue
		}
		aggs := spec.Aggregations
		if result.IsRaw {
			aggs = []Aggregation{""}
		} else if len(aggs) == 0 {
			aggs = []Aggregation{AggAvg}
		}
		for aggIdx, agg := range aggs {
			var seenEntities map[string]bool
			if len(req.Entities.IDs) > 0 && (result.IsRaw || req.Grouping != GroupMerged) {
				seenEntities = make(map[string]bool, len(req.Entities.IDs))
			}
			groups := map[string]*MetricSeries{}
			add := func(entity string, tags map[string]string, id *SeriesIdentity, mv MetricValue) {
				key := querySeriesKey(entity, tags, id)
				ser := groups[key]
				if ser == nil {
					ser = &MetricSeries{MetricName: spec.Name, EntityID: entity, Aggregation: agg, Tags: tags, Interval: result.Intervals[spec.Name]}
					groups[key] = ser
					if seenEntities != nil {
						seenEntities[entity] = true
					}
				}
				if req.Fill.PingNegativeAsNull && (spec.Name == MetricPingLatency || spec.Name == MetricPingLoss) && mv.Value != nil && *mv.Value == -1 {
					mv.Value = nil
				}
				ser.Points = append(ser.Points, mv)
			}
			if result.IsRaw {
				for _, p := range result.Raw[spec.Name] {
					v := p.Value
					add(p.EntityID, p.Tags, p.SeriesIdentity, MetricValue{Time: p.Timestamp, Value: &v, Count: 1, Tags: p.Tags, Labels: p.Labels})
				}
				if detach {
					delete(result.Raw, spec.Name)
				}
			} else {
				for _, p := range result.Values[spec.Name][agg] {
					v := p.Value
					add(p.EntityID, p.Tags, p.SeriesIdentity, MetricValue{Time: p.Bucket, Value: &v, Count: p.Count, Tags: p.Tags})
				}
				if detach {
					keep := false
					for _, next := range aggs[aggIdx+1:] {
						keep = keep || next == agg
					}
					if !keep {
						delete(result.Values[spec.Name], agg)
					}
				}
			}
			seed := func(id string) {
				groups[querySeriesKey(id, req.Tags, nil)] = &MetricSeries{MetricName: spec.Name, EntityID: id, Aggregation: agg, Tags: req.Tags, Interval: result.Intervals[spec.Name]}
				if seenEntities != nil {
					seenEntities[id] = true
				}
			}
			if result.IsRaw || req.Grouping != GroupMerged {
				for _, id := range req.Entities.IDs {
					if !seenEntities[id] {
						seed(id)
					}
				}
			}
			if len(groups) == 0 {
				ids := req.Entities.IDs
				if len(ids) == 0 || (!result.IsRaw && req.Grouping == GroupMerged) {
					ids = []string{""}
				}
				for _, id := range ids {
					seed(id)
				}
			}
			keys := make([]string, 0, len(groups))
			for k := range groups {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				ser := *groups[k]
				sort.SliceStable(ser.Points, func(i, j int) bool { return ser.Points[i].Time.Before(ser.Points[j].Time) })
				if req.Fill.Gaps {
					ser = fillMetricSeriesOwned(ser, req.Start, req.End)
				}
				if req.Order == OrderDesc {
					for i, j := 0, len(ser.Points)-1; i < j; i, j = i+1, j-1 {
						ser.Points[i], ser.Points[j] = ser.Points[j], ser.Points[i]
					}
				}
				out = append(out, ser)
			}
		}
	}
	return out, ctx.Err()
}

func FillMetricSeries(series MetricSeries, start, end time.Time) MetricSeries {
	series.Points = append([]MetricValue(nil), series.Points...)
	return fillMetricSeriesOwned(series, start, end)
}

func fillMetricSeriesOwned(series MetricSeries, start, end time.Time) MetricSeries {
	deltas := make([]time.Duration, 0, len(series.Points))
	for i := 1; i < len(series.Points); i++ {
		if d := series.Points[i].Time.Sub(series.Points[i-1].Time); d > 0 {
			deltas = append(deltas, d)
		}
	}
	expected := series.Interval
	if len(deltas) >= 2 {
		sort.Slice(deltas, func(i, j int) bool { return deltas[i] < deltas[j] })
		if obs := deltas[(len(deltas)-1)/4]; obs > expected {
			expected = obs
		}
	}
	if expected > 0 {
		series.Interval = expected
	}
	nullPt := func(at time.Time) MetricValue { return MetricValue{Time: at.UTC(), Tags: series.Tags} }
	n := len(series.Points)
	if n == 0 {
		series.Points = append(series.Points, nullPt(start), nullPt(end))
		return series
	}
	leading := start.Before(series.Points[0].Time)
	isGap := func(i int) bool {
		return i > 0 && expected > 0 && series.Points[i-1].Value != nil && series.Points[i].Value != nil &&
			series.Points[i].Time.Sub(series.Points[i-1].Time) > expected+expected/2
	}
	extra := 0
	if leading {
		extra++
	}
	for i := 1; i < n; i++ {
		if isGap(i) {
			extra++
		}
	}
	if extra == 0 {
		return series
	}
	if cap(series.Points) < n+extra {
		pts := make([]MetricValue, n+extra)
		copy(pts, series.Points)
		series.Points = pts
	} else {
		series.Points = series.Points[:n+extra]
	}
	w := n + extra - 1
	for i := n - 1; i >= 0; i-- {
		insert := isGap(i)
		var at time.Time
		if insert {
			at = series.Points[i-1].Time.Add(expected)
		}
		series.Points[w] = series.Points[i]
		w--
		if insert {
			series.Points[w] = nullPt(at)
			w--
		}
	}
	if leading {
		series.Points[0] = nullPt(start)
	}
	return series
}

// --- Legacy record reconstruction queries ---

type RecordQueryOptions struct {
	MetricNames []string
	MaxPoints   int
}

func QueryRecords(ctx context.Context, uuid string, start, end time.Time, opts ...RecordQueryOptions) ([]models.Record, error) {
	if uuid == "" {
		return GetRecordsByTime(ctx, start, end, opts...)
	}
	return GetRecordsByClientAndTime(ctx, uuid, start, end, opts...)
}

func GetRecordsByClientAndTime(ctx context.Context, clientUUID string, start, end time.Time, opts ...RecordQueryOptions) ([]models.Record, error) {
	return queryLegacyRecords(ctx, clientUUID, start, end, false, opts...)
}

func GetRecordsByTime(ctx context.Context, start, end time.Time, opts ...RecordQueryOptions) ([]models.Record, error) {
	return queryLegacyRecords(ctx, "", start, end, true, opts...)
}

func queryLegacyRecords(ctx context.Context, clientUUID string, start, end time.Time, allEntities bool, opts ...RecordQueryOptions) ([]models.Record, error) {
	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}
	var opt RecordQueryOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	names := opt.MetricNames
	if len(names) == 0 {
		names = loadRecordMetricNames
	}
	specs := make([]MetricSpec, len(names))
	for i, name := range names {
		specs[i] = MetricSpec{Name: name, Aggregations: []Aggregation{recordMetricAgg(name)}}
	}
	entities, grouping := EntityScope{All: allEntities}, GroupMerged
	if allEntities {
		grouping = GroupEntity
	} else {
		entities.IDs = []string{clientUUID}
	}
	rounding := RoundFloor
	if opt.MaxPoints > 0 {
		rounding = RoundCeil
	}
	loaded, err := QueryMetrics(ctx, MetricsQuery{
		Store: s, Mode: QuerySeries, Source: SourceRollup,
		OmitTags: true, OmitLabels: true, CompactDefinitions: true,
		Entities: entities, Specs: specs, Start: start, End: end,
		Order: OrderAsc, Grouping: grouping,
		Budget:   PointBudget{PerSeries: 500, Total: opt.MaxPoints},
		Rounding: rounding, AllowMissing: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to query metrics: %w", err)
	}
	type recKey struct {
		client string
		ts     int64
	}
	capacity := 0
	for name, aggs := range loaded.Values {
		capacity = max(capacity, len(aggs[recordMetricAgg(name)]))
	}
	recs := make([]models.Record, 0, capacity)
	idxMap := make(map[recKey]int, capacity)
	for name, aggs := range loaded.Values {
		for _, pt := range aggs[recordMetricAgg(name)] {
			eid := pt.EntityID
			if eid == "" {
				eid = clientUUID
			}
			k := recKey{eid, pt.Bucket.Unix()}
			idx, ok := idxMap[k]
			if !ok {
				idx = len(recs)
				idxMap[k] = idx
				recs = append(recs, models.Record{Client: eid, Time: pt.Bucket.UTC()})
			}
			applyRecordMetricValue(&recs[idx], name, pt.Value)
		}
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Client != recs[j].Client {
			return recs[i].Client < recs[j].Client
		}
		return recs[i].Time.Before(recs[j].Time)
	})
	return recs, nil
}

func recordMetricAgg(name string) Aggregation {
	switch name {
	case MetricTrafficUp, MetricTrafficDown:
		return AggSum
	case MetricNetTotalUp, MetricNetTotalDown:
		return AggLast
	default:
		return AggAvg
	}
}

func applyRecordMetricValue(rec *models.Record, name string, v float64) {
	switch name {
	case MetricCPU:
		rec.Cpu = float32(v)
	case MetricGPU:
		rec.Gpu = float32(v)
	case MetricRAM:
		rec.Ram = int64(v)
	case MetricSwap:
		rec.Swap = int64(v)
	case MetricLoad:
		rec.Load = float32(v)
	case MetricDisk:
		rec.Disk = int64(v)
	case MetricNetIn:
		rec.NetIn = int64(v)
	case MetricNetOut:
		rec.NetOut = int64(v)
	case MetricNetTotalUp:
		rec.NetTotalUp = int64(v)
	case MetricNetTotalDown:
		rec.NetTotalDown = int64(v)
	case MetricTrafficUp:
		rec.TrafficUp = int64(v)
	case MetricTrafficDown:
		rec.TrafficDown = int64(v)
	case MetricProcess:
		rec.Process = int(v)
	case MetricConnections:
		rec.Connections = int(v)
	case MetricConnectionsUDP:
		rec.ConnectionsUdp = int(v)
	}
}

func GetGPURecordsByClientAndTime(ctx context.Context, clientUUID string, start, end time.Time) ([]models.GPURecord, error) {
	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}
	specs := make([]MetricSpec, len(gpuDeviceRecordMetricNames))
	for i, name := range gpuDeviceRecordMetricNames {
		specs[i] = MetricSpec{Name: name}
	}
	loaded, err := QueryMetrics(ctx, MetricsQuery{
		Store: s, Mode: QueryPoints, Source: SourceRaw,
		OmitLabels: true, CompactDefinitions: true,
		Entities: EntityScope{IDs: []string{clientUUID}}, Specs: specs,
		Start: start, End: end, Order: OrderAsc, AllowMissing: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to query GPU metrics: %w", err)
	}
	type gpuKey struct {
		deviceIndex int
		ts          int64
	}
	recMap := make(map[gpuKey]*models.GPURecord)
	for _, name := range gpuDeviceRecordMetricNames {
		for _, p := range loaded.Raw[name] {
			var devIdx int
			if idx, ok := p.Tags["device_index"]; ok {
				fmt.Sscanf(idx, "%d", &devIdx)
			}
			k := gpuKey{devIdx, p.Timestamp.Unix()}
			rec := recMap[k]
			if rec == nil {
				rec = &models.GPURecord{Client: clientUUID, Time: p.Timestamp.UTC(), DeviceIndex: devIdx, DeviceName: p.Tags["device_name"]}
				recMap[k] = rec
			}
			switch name {
			case MetricGPUDeviceUsage:
				rec.Utilization = float32(p.Value)
			case MetricGPUMem:
				rec.MemUsed = int64(p.Value)
			case MetricGPUMemTotal:
				rec.MemTotal = int64(p.Value)
			case MetricGPUTemp:
				rec.Temperature = p.Value
			}
		}
	}
	out := make([]models.GPURecord, 0, len(recMap))
	for _, rec := range recMap {
		out = append(out, *rec)
	}
	return out, nil
}

// PingBucket keeps the chart sample separate from the probes it represents.
type PingBucket struct {
	Client         string
	TaskID         uint
	Time           time.Time
	Last, Min, Max int
	Mean           float64
	Latency        AggregatePoint // median with the successful latency distribution
}

func (b PingBucket) ValidCount() int {
	if b.Latency.Value < 0 {
		return 0
	}
	return b.Latency.ValidCount()
}

func (b PingBucket) Record() models.PingRecord {
	return models.PingRecord{Client: b.Client, TaskId: b.TaskID, Time: b.Time, Value: b.Last}
}

func GetPingRecords(ctx context.Context, clientUUID string, taskID int, start, end time.Time) ([]models.PingRecord, error) {
	buckets, err := GetPingBuckets(ctx, clientUUID, taskID, start, end)
	if err != nil {
		return nil, err
	}
	out := make([]models.PingRecord, len(buckets))
	for i, b := range buckets {
		out[i] = b.Record()
	}
	return out, nil
}

func GetPingBuckets(ctx context.Context, clientUUID string, taskID int, start, end time.Time) ([]PingBucket, error) {
	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}
	q := MetricsQuery{
		Store: s, Mode: QuerySeries, Source: SourceRollup, CompactDefinitions: true,
		Entities: EntityScope{All: clientUUID == ""},
		Specs: []MetricSpec{
			{Name: MetricPingLatency, Aggregations: []Aggregation{AggLast, AggMin, AggMax, AggAvg, AggP50}},
			{Name: MetricPingLoss, Aggregations: []Aggregation{AggSum}},
		},
		Start: start, End: end, Order: OrderAsc, Grouping: GroupSeries,
		Budget: PointBudget{PerSeries: 4000}, Rounding: RoundFloor, AllowMissing: true,
	}
	if clientUUID != "" {
		q.Entities.IDs = []string{clientUUID}
	}
	if taskID >= 0 {
		q.Tags = map[string]string{"task_id": fmt.Sprintf("%d", taskID)}
	}
	loaded, err := QueryMetrics(ctx, q)
	if err != nil {
		return nil, err
	}
	// All non-rate columns come from the same sorted keys in metricSeriesAcc.points.
	cols := loaded.Values[MetricPingLatency]
	out := make([]PingBucket, 0, len(cols[AggLast]))
	for i, p := range cols[AggLast] {
		var tid uint64
		if raw, ok := p.Tags["task_id"]; ok {
			fmt.Sscanf(raw, "%d", &tid)
		}
		out = append(out, PingBucket{
			Client: p.EntityID, TaskID: uint(tid), Time: p.Bucket.UTC(), Last: int(p.Value),
			Min: int(cols[AggMin][i].Value), Max: int(cols[AggMax][i].Value),
			Mean: cols[AggAvg][i].Value, Latency: cols[AggP50][i],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}
