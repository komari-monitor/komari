package metricstore

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"
)

type batchSeriesGroupKey struct {
	resolution time.Duration
	needDigest bool
}

type batchSeriesGroup struct {
	key         batchSeriesGroupKey
	metricNames map[string]struct{}
	fields      rollupReadFields
}

type seriesIdentity struct {
	metricName, entityID, tagsHash string
}

type seriesReadMeta struct {
	outputIdentity *SeriesIdentity
	id             int64
	metricName     string
	entityID       string
	tagsHash       string
	tagsJSON       string
	tags           map[string]string
}

type rollupRateSample struct {
	timestamp int64
	value     float64
}

type rollupAggState struct {
	failed         int // number of failed probes in a ping latency group
	outputIdentity *SeriesIdentity
	summary        *rollupBucket
	rateSamples    []rollupRateSample
	tags           map[string]string
}

type metricSeriesAcc struct {
	includeIdentity  bool
	entityIdentities map[string]*SeriesIdentity
	spec             BatchSeriesSpec
	compression      float64
	needDigest       bool
	needSummary      bool
	needRate         bool
	groups           map[rollupKey]*rollupAggState
	rateGroups       map[rollupKey]*rollupAggState
}

// SeriesBatch scans each selected backing tier once, transparently folding any
// unsealed trailing coarse window from finer persisted tiers and active hot
// 1-minute buckets into the requested output interval.
func (s *Store) SeriesBatch(ctx context.Context, query BatchSeriesQuery, now time.Time) (BatchSeriesResult, error) {
	if err := s.ensureOpen(); err != nil {
		return BatchSeriesResult{}, err
	}
	if err := query.Validate(); err != nil {
		return BatchSeriesResult{}, err
	}
	query = query.normalized()
	now = now.UTC()

	defs, accs, err := s.scanSeriesBatch(ctx, query, now)
	if err != nil {
		return BatchSeriesResult{}, err
	}
	result := BatchSeriesResult{
		Definitions: defs,
		Values:      make(map[string]map[Aggregation][]AggregatePoint, len(query.Specs)),
	}
	for name, acc := range accs {
		var loss map[rollupKey]*rollupAggState
		if name == MetricPingLatency && slices.ContainsFunc(acc.spec.Aggregations, excludesPingFailures) {
			loss, err = s.pingLossBuckets(ctx, query, now, acc, accs[MetricPingLoss])
			if err != nil {
				return BatchSeriesResult{}, err
			}
		}
		result.Values[name] = acc.points(query.Order, loss)
	}
	return result, nil
}

// Reuse the paired series when available. A latency-only query or a different
// loss resolution needs an extra scan only if a bucket contains failures.
func (s *Store) pingLossBuckets(ctx context.Context, query BatchSeriesQuery, now time.Time, latency, loss *metricSeriesAcc) (map[rollupKey]*rollupAggState, error) {
	spec := latency.spec
	if loss != nil && loss.spec.Interval == spec.Interval &&
		loss.spec.PreserveSeries == spec.PreserveSeries && loss.spec.GroupByEntity == spec.GroupByEntity &&
		rollupFieldsForAggregations(loss.spec.Aggregations)&rollupReadSum != 0 {
		return loss.groups, nil
	}
	for _, st := range latency.groups {
		if st.summary.min != -1 {
			continue
		}
		spec.MetricName, spec.Aggregations = MetricPingLoss, []Aggregation{AggSum}
		query.Specs = []BatchSeriesSpec{spec}
		_, extra, err := s.scanSeriesBatch(ctx, query, now)
		if err != nil {
			return nil, err
		}
		return extra[MetricPingLoss].groups, nil
	}
	return nil, nil
}

func (s *Store) scanSeriesBatch(ctx context.Context, query BatchSeriesQuery, now time.Time) (map[string]Definition, map[string]*metricSeriesAcc, error) {
	metricNames := make([]string, len(query.Specs))
	for i, spec := range query.Specs {
		metricNames[i] = spec.MetricName
	}
	defs, err := s.loadBatchDefinitions(ctx, metricNames, query.CompactDefinitions)
	if err != nil {
		return nil, nil, err
	}

	basePolicy := s.rollupPolicy()
	accs := make(map[string]*metricSeriesAcc, len(query.Specs))
	groups := make(map[batchSeriesGroupKey]*batchSeriesGroup)

	for _, spec := range query.Specs {
		acc := &metricSeriesAcc{
			includeIdentity: query.IncludeSeriesIdentity,
			spec:            spec,
			compression:     basePolicy.compression(),
			groups:          make(map[rollupKey]*rollupAggState),
			rateGroups:      make(map[rollupKey]*rollupAggState),
		}
		for _, agg := range spec.Aggregations {
			if agg == AggRate {
				acc.needRate = true
			} else {
				acc.needSummary = true
			}
			// A mixed ping bucket stores -1 as min. Its digest retains
			// the fastest successful probe for min-only requests too.
			if isPercentile(agg) || (spec.MetricName == MetricPingLatency && agg == AggMin) {
				acc.needDigest = true
			}
		}
		accs[spec.MetricName] = acc

		policy := basePolicy
		if def, ok := defs[spec.MetricName]; ok {
			if def.RetentionDays <= 0 {
				continue
			}
			policy = policy.withMetricRetention(time.Duration(def.RetentionDays) * 24 * time.Hour)
		}
		if len(policy.Tiers) == 0 {
			continue
		}
		res := seriesResolutionForPolicy(query.Start, spec.Interval, now, policy)
		gk := batchSeriesGroupKey{resolution: res, needDigest: acc.needDigest}
		g := groups[gk]
		if g == nil {
			g = &batchSeriesGroup{key: gk, metricNames: make(map[string]struct{})}
			groups[gk] = g
		}
		g.metricNames[spec.MetricName] = struct{}{}
		g.fields |= rollupFieldsForAggregations(spec.Aggregations)
		if spec.MetricName == MetricPingLatency && slices.ContainsFunc(spec.Aggregations, excludesPingFailures) {
			g.fields |= rollupReadMin | rollupReadMax
			if acc.needDigest {
				g.fields |= rollupReadDigest
			}
		}
	}

	s.rollupViewMu.RLock()
	defer s.rollupViewMu.RUnlock()

	seriesByID, seriesByIdentity, err := s.loadSeriesDictionary(ctx, seriesDictPlan{
		MetricNames: metricNames, EntityIDs: query.EntityIDs, Tags: query.Tags, OmitTags: query.OmitTags,
	})
	if err != nil {
		return nil, nil, err
	}

	ordered := make([]*batchSeriesGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	slices.SortFunc(ordered, func(a, b *batchSeriesGroup) int {
		if c := cmp.Compare(a.key.resolution, b.key.resolution); c != 0 {
			return c
		}
		if a.key.needDigest == b.key.needDigest {
			return 0
		}
		if a.key.needDigest {
			return 1
		}
		return -1
	})

	for _, g := range ordered {
		if err := s.scanRollupGroupWithTail(ctx, query, basePolicy, g, seriesByID, seriesByIdentity, accs); err != nil {
			return nil, nil, err
		}
	}
	return defs, accs, nil
}

// scanRollupGroupWithTail reads the selected tier and transparently folds any
// trailing unsealed window from finer persisted tiers down through 1m + hot.
func (s *Store) scanRollupGroupWithTail(
	ctx context.Context,
	query BatchSeriesQuery,
	policy RollupPolicy,
	group *batchSeriesGroup,
	seriesByID map[int64]*seriesReadMeta,
	seriesByIdentity map[seriesIdentity]*seriesReadMeta,
	accs map[string]*metricSeriesAcc,
) error {
	startIdx := -1
	for i, tr := range policy.Tiers {
		if tr.Interval == group.key.resolution {
			startIdx = i
			break
		}
	}
	endMS := query.End.UnixMilli()
	initialStart := bucketStartMillis(query.Start.UnixMilli(), group.key.resolution.Milliseconds())

	// Track per-series remaining start timestamp so one series having a coarse
	// bucket never hides finer-tier or hot data for another series in that window.
	remaining := make(map[int64]int64)
	for sid, meta := range seriesByID {
		if _, ok := group.metricNames[meta.metricName]; ok {
			remaining[sid] = initialStart
		}
	}

	if startIdx < 0 {
		// Unconfigured resolution fallback: scan once directly.
		_, err := s.scanPersistedTier(ctx, group.key.resolution, group.fields, remaining, endMS, seriesByID, accs)
		return err
	}

	for j := startIdx; j >= 0 && len(remaining) > 0; j-- {
		tierRes := policy.Tiers[j].Interval
		tierMS := tierRes.Milliseconds()
		maxSeen, err := s.scanPersistedTier(ctx, tierRes, group.fields, remaining, endMS, seriesByID, accs)
		if err != nil {
			return err
		}
		if j > 0 {
			for sid := range remaining {
				if mb, ok := maxSeen[sid]; ok {
					nextStart := mb + tierMS
					if nextStart > endMS {
						delete(remaining, sid)
					} else if nextStart > remaining[sid] {
						remaining[sid] = nextStart
					}
				}
			}
		}
	}

	return s.scanHotRollupGroup(query, group.metricNames, initialStart, remaining, endMS, seriesByIdentity, accs)
}

const mysqlRollupSeriesChunkSize = 60000

func (s *Store) scanPersistedTier(
	ctx context.Context,
	resolution time.Duration,
	fields rollupReadFields,
	seriesStarts map[int64]int64,
	endMS int64,
	seriesByID map[int64]*seriesReadMeta,
	accs map[string]*metricSeriesAcc,
) (map[int64]int64, error) {
	maxSeen := make(map[int64]int64, len(seriesStarts))
	if len(seriesStarts) == 0 {
		return maxSeen, nil
	}
	resID, found, err := s.lookupResolutionID(ctx, resolution)
	if err != nil || !found {
		return maxSeen, err
	}
	// Group series IDs by their start timestamp (almost always a single group).
	byStart := make(map[int64][]int64)
	for sid, start := range seriesStarts {
		byStart[start] = append(byStart[start], sid)
	}
	for startMS, sids := range byStart {
		slices.Sort(sids)
		chunkSize := len(sids)
		if s.cfg.Driver == DriverMySQL && chunkSize > mysqlRollupSeriesChunkSize {
			chunkSize = mysqlRollupSeriesChunkSize
		}
		for off := 0; off < len(sids); off += chunkSize {
			plan := rollupReadPlan{
				SeriesIDs:    sids[off:min(off+chunkSize, len(sids))],
				ResolutionID: resID,
				StartMilli:   startMS,
				EndMilli:     endMS,
				Fields:       fields,
			}
			q, args := s.cfg.Driver.renderRollupRead(s.tables, plan.indexName(s.cfg.TablePrefix), plan)
			if err := s.scanRollupPlanRows(ctx, q, args, fields, seriesByID, accs, maxSeen); err != nil {
				return nil, err
			}
		}
	}
	return maxSeen, nil
}

func (s *Store) scanRollupPlanRows(
	ctx context.Context,
	query string,
	args []any,
	fields rollupReadFields,
	seriesByID map[int64]*seriesReadMeta,
	accs map[string]*metricSeriesAcc,
	maxSeen map[int64]int64,
) error {
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	var sid, bucket, count, firstTS, lastTS int64
	var sum, sumSq, minV, maxV, firstV, lastV float64
	var digestBlob []byte
	dest := []any{&sid, &bucket, &count}
	if fields&rollupReadSum != 0 {
		dest = append(dest, &sum)
	}
	if fields&rollupReadSumSq != 0 {
		dest = append(dest, &sumSq)
	}
	if fields&rollupReadMin != 0 {
		dest = append(dest, &minV)
	}
	if fields&rollupReadMax != 0 {
		dest = append(dest, &maxV)
	}
	if fields&rollupReadFirst != 0 {
		dest = append(dest, &firstV, &firstTS)
	}
	if fields&rollupReadLast != 0 {
		dest = append(dest, &lastV, &lastTS)
	}
	if fields&rollupReadDigest != 0 {
		dest = append(dest, &digestBlob)
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		meta := seriesByID[sid]
		if prev, ok := maxSeen[sid]; !ok || bucket > prev {
			maxSeen[sid] = bucket
		}
		acc := accs[meta.metricName]
		var dig *TDigest
		if acc.needDigest {
			var err error
			if dig, err = digestFromRollupLazy(count, minV, maxV, digestBlob); err != nil {
				return err
			}
		}
		acc.consume(meta, bucket, count, sum, sumSq, minV, maxV, firstV, firstTS, lastV, lastTS, dig)
	}
	return rows.Err()
}

func (s *Store) scanHotRollupGroup(
	query BatchSeriesQuery,
	metricNames map[string]struct{},
	initialStart int64,
	remainingSeries map[int64]int64,
	endMS int64,
	seriesByIdentity map[seriesIdentity]*seriesReadMeta,
	accs map[string]*metricSeriesAcc,
) error {
	entitySet := stringSet(query.EntityIDs)
	s.hotMu.RLock()
	defer s.hotMu.RUnlock()
	for k, b := range s.hot {
		if _, ok := metricNames[k.metricName]; !ok || k.bucket > endMS || b.count == 0 {
			continue
		}
		if len(entitySet) > 0 {
			if _, ok := entitySet[k.entityID]; !ok {
				continue
			}
		}
		meta, matched, err := memorySeriesMeta(seriesByIdentity, k.metricName, k.entityID, k.tagsHash, b.tagsJSON, query.Tags, query.OmitTags)
		if err != nil {
			return err
		}
		if !matched {
			continue
		}
		startMS := initialStart
		if meta.id != 0 {
			var active bool
			startMS, active = remainingSeries[meta.id]
			if !active {
				continue
			}
		}
		if k.bucket < startMS {
			continue
		}
		accs[k.metricName].consume(meta, k.bucket, b.count, b.sum, b.sumSq, b.min, b.max, b.firstVal, b.firstTS, b.lastVal, b.lastTS, b.digest)
	}
	return nil
}

func memorySeriesMeta(byID map[seriesIdentity]*seriesReadMeta, metricName, entityID, tagsHash, tagsJSON string, filter map[string]string, omitTags bool) (*seriesReadMeta, bool, error) {
	id := seriesIdentity{metricName, entityID, tagsHash}
	if meta := byID[id]; meta != nil {
		return meta, true, nil
	}
	var tags map[string]string
	if !omitTags || len(filter) > 0 {
		var err error
		tags, err = decodeMapString(tagsJSON)
		if err != nil {
			return nil, false, err
		}
	}
	if !tagsMatch(tags, filter) {
		return nil, false, nil
	}
	if omitTags {
		tags = nil
	}
	meta := &seriesReadMeta{metricName: metricName, entityID: entityID, tagsHash: tagsHash, tagsJSON: tagsJSON, tags: tags}
	byID[id] = meta
	return meta, true, nil
}

func (s *Store) loadSeriesDictionary(ctx context.Context, plan seriesDictPlan) (map[int64]*seriesReadMeta, map[seriesIdentity]*seriesReadMeta, error) {
	q, args := s.cfg.Driver.renderSeriesDictionary(s.tables, s.cfg.TablePrefix+"series_metric_entity_idx", plan)
	rows, err := s.reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byID := make(map[int64]*seriesReadMeta)
	byIdentity := make(map[seriesIdentity]*seriesReadMeta)
	for rows.Next() {
		var meta seriesReadMeta
		var rawTags any
		dest := []any{&meta.id, &meta.metricName, &meta.entityID, &meta.tagsHash}
		if !plan.OmitTags {
			dest = append(dest, &rawTags)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		if !plan.OmitTags {
			if meta.tagsJSON, err = rawJSONToString(rawTags); err != nil {
				return nil, nil, err
			}
			if meta.tags, err = decodeMapString(meta.tagsJSON); err != nil {
				return nil, nil, err
			}
		}
		byID[meta.id] = &meta
		byIdentity[seriesIdentity{meta.metricName, meta.entityID, meta.tagsHash}] = &meta
	}
	return byID, byIdentity, rows.Err()
}

func (a *metricSeriesAcc) consume(meta *seriesReadMeta, sourceBucket, count int64, sum, sumSq, minV, maxV, firstV float64, firstTS int64, lastV float64, lastTS int64, digest *TDigest) *rollupAggState {
	bucket := bucketStartMillis(sourceBucket, a.spec.Interval.Milliseconds())
	key := rollupKey{bucket: bucket}
	if a.spec.PreserveSeries || a.spec.GroupByEntity {
		key.entityID = meta.entityID
	}
	if a.spec.PreserveSeries {
		key.tagsHash = meta.tagsHash
	}
	var state *rollupAggState
	if a.needSummary {
		state = a.groups[key]
		if state == nil {
			state = &rollupAggState{
				summary:        newRollupBucket(a.compression, a.needDigest),
				outputIdentity: a.outputIdentity(meta, key.entityID, a.spec.PreserveSeries),
			}
			if a.spec.PreserveSeries {
				state.tags = meta.tags
			}
			a.groups[key] = state
		}
		state.summary.mergeValues(count, sum, sumSq, minV, maxV, firstV, firstTS, lastV, lastTS, digest)
	}
	if a.needRate {
		rk := rollupKey{entityID: meta.entityID, tagsHash: meta.tagsHash, bucket: bucket}
		rs := a.rateGroups[rk]
		if rs == nil {
			rs = &rollupAggState{tags: meta.tags, outputIdentity: a.outputIdentity(meta, meta.entityID, true)}
			a.rateGroups[rk] = rs
		}
		rs.rateSamples = append(rs.rateSamples, rollupRateSample{timestamp: lastTS, value: lastV})
	}
	return state
}

func (a *metricSeriesAcc) outputIdentity(meta *seriesReadMeta, entity string, preserve bool) *SeriesIdentity {
	if !a.includeIdentity {
		return nil
	}
	if preserve {
		if meta.outputIdentity == nil {
			meta.outputIdentity = NewSeriesIdentity(entity, meta.tags)
		}
		return meta.outputIdentity
	}
	if a.entityIdentities == nil {
		a.entityIdentities = make(map[string]*SeriesIdentity)
	}
	if id := a.entityIdentities[entity]; id != nil {
		return id
	}
	id := NewSeriesIdentity(entity, nil)
	a.entityIdentities[entity] = id
	return id
}

func (a *metricSeriesAcc) points(order Order, loss map[rollupKey]*rollupAggState) map[Aggregation][]AggregatePoint {
	out := make(map[Aggregation][]AggregatePoint, len(a.spec.Aggregations))
	keys := make([]rollupKey, 0, len(a.groups))
	for k := range a.groups {
		keys = append(keys, k)
	}
	sortSeriesKeys(keys, order)

	var rateKeys []rollupKey
	if a.needRate {
		rateKeys = make([]rollupKey, 0, len(a.rateGroups))
		for k := range a.rateGroups {
			rateKeys = append(rateKeys, k)
		}
		sortSeriesKeys(rateKeys, order)
	}

	if a.spec.MetricName == MetricPingLatency {
		for k, st := range a.groups {
			st.preparePingStats(loss[k])
		}
	}
	for _, agg := range a.spec.Aggregations {
		if agg == AggRate {
			pts := make([]AggregatePoint, 0, len(rateKeys))
			for _, k := range rateKeys {
				rs := a.rateGroups[k]
				pts = append(pts, AggregatePoint{
					Bucket: fromMillis(k.bucket), EntityID: k.entityID, Tags: rs.tags,
					Value: computeRate(rs.rateSamples), Count: len(rs.rateSamples), SeriesIdentity: rs.outputIdentity,
				})
			}
			out[agg] = pts
			continue
		}
		pts := make([]AggregatePoint, 0, len(keys))
		frac, percentile := parsePercentile(agg)
		pingPercentile := a.spec.MetricName == MetricPingLatency && percentile
		for _, k := range keys {
			st := a.groups[k]
			var val float64
			if pingPercentile && st.summary.digest != nil {
				val = st.summary.digest.PingQuantile(frac)
			} else {
				val, _ = st.summary.value(agg)
			}
			point := AggregatePoint{
				Bucket: fromMillis(k.bucket), EntityID: k.entityID, Tags: st.tags,
				Value: val, Count: int(st.summary.count), SeriesIdentity: st.outputIdentity,
			}
			if st.failed > 0 && excludesPingFailures(agg) {
				point.excludePingFailures(agg, st.summary, st.failed)
			}
			if pingPercentile {
				point.distribution = st.summary.digest
			}
			pts = append(pts, point)
		}
		out[agg] = pts
	}
	return out
}

func excludesPingFailures(agg Aggregation) bool {
	return agg == AggAvg || agg == AggStdDev || agg == AggMin || agg == AggMax || isPercentile(agg)
}

// Failed probes contribute -1 to the sum and 1 to the sum of squares.
// Keep Count for loss reporting and the failure sentinel when none succeeded.
func (p *AggregatePoint) excludePingFailures(agg Aggregation, latency *rollupBucket, lost int) {
	if lost <= 0 || lost > p.Count {
		return
	}
	p.excluded = lost
	if valid := p.ValidCount(); valid > 0 {
		if agg == AggMin && latency.digest != nil && latency.digest.Count() > 0 {
			p.Value = latency.digest.min
		}
		if agg != AggAvg && agg != AggStdDev {
			return
		}
		mean := (latency.sum + float64(lost)) / float64(valid)
		p.Value = mean
		if agg == AggStdDev {
			variance := max(0.0, (latency.sumSq-float64(lost))/float64(valid)-mean*mean)
			p.Value = math.Sqrt(variance)
		}
	} else {
		p.Value = -1
	}
}

func sortSeriesKeys(keys []rollupKey, order Order) {
	slices.SortFunc(keys, func(a, b rollupKey) int {
		c := cmp.Compare(a.bucket, b.bucket)
		if c == 0 {
			c = cmp.Compare(a.entityID, b.entityID)
		}
		if c == 0 {
			c = cmp.Compare(a.tagsHash, b.tagsHash)
		}
		if order == OrderDesc {
			return -c
		}
		return c
	})
}

func computeRate(samples []rollupRateSample) float64 {
	if len(samples) < 2 {
		return 0
	}
	slices.SortFunc(samples, func(a, b rollupRateSample) int { return cmp.Compare(a.timestamp, b.timestamp) })
	dt := float64(samples[len(samples)-1].timestamp-samples[0].timestamp) / 1000.0
	if dt <= 0 {
		return 0
	}
	var delta float64
	for i := 1; i < len(samples); i++ {
		if d := samples[i].value - samples[i-1].value; d > 0 {
			delta += d
		}
	}
	return delta / dt
}

func rollupFieldsForAggregations(aggs []Aggregation) rollupReadFields {
	var f rollupReadFields
	for _, agg := range aggs {
		switch agg {
		case AggAvg, AggSum:
			f |= rollupReadSum
		case AggMin:
			f |= rollupReadMin
		case AggMax:
			f |= rollupReadMax
		case AggFirst:
			f |= rollupReadFirst
		case AggLast, AggRate:
			f |= rollupReadLast
		case AggStdDev:
			f |= rollupReadSum | rollupReadSumSq
		default:
			if isPercentile(agg) {
				f |= rollupReadMin | rollupReadMax | rollupReadDigest
			}
		}
	}
	return f
}

func seriesResolutionForPolicy(start time.Time, interval time.Duration, now time.Time, policy RollupPolicy) time.Duration {
	var best *RollupTier
	startUTC, nowUTC := start.UTC(), now.UTC()
	for i := range policy.Tiers {
		tr := &policy.Tiers[i]
		if interval >= tr.Interval && interval%tr.Interval == 0 && !nowUTC.Add(-tr.Retention).After(startUTC) {
			best = tr
		}
	}
	if best != nil {
		return best.Interval
	}
	for i := len(policy.Tiers) - 1; i >= 0; i-- {
		tr := policy.Tiers[i]
		if interval >= tr.Interval && interval%tr.Interval == 0 {
			return tr.Interval
		}
	}
	return policy.Tiers[0].Interval
}

func (s *Store) CompatibleSeriesInterval(start, now time.Time, interval time.Duration) time.Duration {
	policy := s.rollupPolicy()
	if interval <= 0 || !policy.Enabled() {
		return interval
	}
	if interval < policy.Tiers[0].Interval {
		interval = policy.Tiers[0].Interval
	}
	backing := policy.Tiers[len(policy.Tiers)-1]
	for _, tr := range policy.Tiers {
		if !now.UTC().Add(-tr.Retention).After(start.UTC()) {
			backing = tr
			break
		}
	}
	if interval <= backing.Interval {
		return backing.Interval
	}
	if rem := interval % backing.Interval; rem != 0 {
		interval += backing.Interval - rem
	}
	return interval
}

// Series is a convenience helper wrapping SeriesBatch for a single metric/aggregation.
func (s *Store) Series(ctx context.Context, q Query, agg Aggregation, interval time.Duration, preserveSeries bool, now time.Time) ([]AggregatePoint, error) {
	var entityIDs []string
	if q.EntityID != "" {
		entityIDs = []string{q.EntityID}
	}
	res, err := s.SeriesBatch(ctx, BatchSeriesQuery{
		Specs:     []BatchSeriesSpec{{MetricName: q.MetricName, Aggregations: []Aggregation{agg}, Interval: interval, PreserveSeries: preserveSeries}},
		EntityIDs: entityIDs, Start: q.Start, End: q.End, Tags: q.Tags, Order: q.Order,
	}, now)
	if err != nil {
		return nil, err
	}
	return res.Values[q.MetricName][agg], nil
}
