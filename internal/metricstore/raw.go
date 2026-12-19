package metricstore

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"time"
)

type rawSeriesKey struct {
	metricName string
	entityID   string
	tagsHash   string
}

type rawSample struct {
	ts         int64
	val        float64
	labelsHash string
	labelsJSON string
	labels     map[string]string
}

type rawSeries struct {
	tagsJSON string
	tags     map[string]string
	samples  []rawSample
}

type preparedPoint struct {
	metricName string
	entityID   string
	ts         int64
	val        float64
	tagsHash   string
	tagsJSON   string
	tags       map[string]string
	labelsHash string
	labelsJSON string
	labels     map[string]string
}

func preparePoints(points []Point) ([]preparedPoint, error) {
	out := make([]preparedPoint, 0, len(points))
	for _, p := range points {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		if err := validateTagKeys(p.Tags); err != nil {
			return nil, err
		}
		th, tj, err := tagsFingerprint(p.Tags)
		if err != nil {
			return nil, err
		}
		lh, lj, err := tagsFingerprint(p.Labels)
		if err != nil {
			return nil, err
		}
		out = append(out, preparedPoint{
			metricName: p.MetricName,
			entityID:   p.EntityID,
			ts:         timeMillis(p.Timestamp),
			val:        p.Value,
			tagsHash:   th,
			tagsJSON:   tj,
			tags:       cloneStringMap(p.Tags),
			labelsHash: lh,
			labelsJSON: lj,
			labels:     cloneStringMap(p.Labels),
		})
	}
	return out, nil
}

// Keep the full oldest minute for rollup replacements. Raw queries still
// enforce the exact ten-minute cutoff in queryRawPointsBatch.
func rawMemoryCutoff(nowMS int64) int64 {
	return bucketStartMillis(nowMS-DefaultRollupRawRetention.Milliseconds(), time.Minute.Milliseconds())
}

func (s *Store) writeRawPoints(prepared []preparedPoint, now time.Time) map[hotRollupKey]struct{} {
	cutoff := rawMemoryCutoff(now.UTC().UnixMilli())
	minuteMS := time.Minute.Milliseconds()
	var rebuild map[hotRollupKey]struct{}
	markRebuild := func(k hotRollupKey) {
		if rebuild == nil {
			rebuild = make(map[hotRollupKey]struct{})
		}
		rebuild[k] = struct{}{}
	}

	s.rawMu.Lock()
	defer s.rawMu.Unlock()
	if s.raw == nil {
		s.raw = make(map[rawSeriesKey]*rawSeries)
	}

	for _, p := range prepared {
		if p.ts < cutoff {
			continue
		}
		rk := rawSeriesKey{metricName: p.metricName, entityID: p.entityID, tagsHash: p.tagsHash}
		ser := s.raw[rk]
		if ser == nil {
			ser = &rawSeries{tagsJSON: p.tagsJSON, tags: p.tags}
			s.raw[rk] = ser
		}
		sample := rawSample{ts: p.ts, val: p.val, labelsHash: p.labelsHash, labelsJSON: p.labelsJSON}
		if len(p.labels) > 0 {
			sample.labels = p.labels
		}
		n := len(ser.samples)
		if n == 0 || p.ts > ser.samples[n-1].ts {
			ser.samples = append(ser.samples, sample)
		} else {
			idx := sort.Search(n, func(i int) bool { return ser.samples[i].ts >= p.ts })
			if idx < n && ser.samples[idx].ts == p.ts {
				old := ser.samples[idx]
				ser.samples[idx] = sample
				bucket := bucketStartMillis(p.ts, minuteMS)
				markRebuild(hotRollupKey{p.metricName, p.entityID, p.tagsHash, old.labelsHash, bucket})
				markRebuild(hotRollupKey{p.metricName, p.entityID, p.tagsHash, p.labelsHash, bucket})
			} else {
				ser.samples = append(ser.samples, rawSample{})
				copy(ser.samples[idx+1:], ser.samples[idx:])
				ser.samples[idx] = sample
			}
		}
		// Trim leading samples past the raw window relative to newest sample or now.
		seriesCutoff := max(cutoff, rawMemoryCutoff(ser.samples[len(ser.samples)-1].ts))
		trimSeriesSamples(ser, seriesCutoff)
	}
	return rebuild
}

func trimSeriesSamples(ser *rawSeries, cutoff int64) {
	if len(ser.samples) == 0 || ser.samples[0].ts >= cutoff {
		return
	}
	idx := sort.Search(len(ser.samples), func(i int) bool { return ser.samples[i].ts >= cutoff })
	if idx >= len(ser.samples) {
		ser.samples = nil
		return
	}
	if idx > 0 {
		remaining := len(ser.samples) - idx
		if remaining <= cap(ser.samples)/2 {
			next := make([]rawSample, remaining)
			copy(next, ser.samples[idx:])
			ser.samples = next
		} else {
			copy(ser.samples, ser.samples[idx:])
			clear(ser.samples[remaining:])
			ser.samples = ser.samples[:remaining]
		}
	}
}

func (s *Store) trimRawWindow(now time.Time) {
	cutoff := rawMemoryCutoff(now.UTC().UnixMilli())
	s.rawMu.Lock()
	defer s.rawMu.Unlock()
	for rk, ser := range s.raw {
		trimSeriesSamples(ser, cutoff)
		if len(ser.samples) == 0 {
			delete(s.raw, rk)
		}
	}
}

func (s *Store) queryRawPoints(ctx context.Context, q Query) ([]Point, error) {
	bq := BatchQuery{
		MetricNames: []string{q.MetricName},
		Start:       q.Start,
		End:         q.End,
		Tags:        q.Tags,
		Order:       q.Order,
	}
	if q.EntityID != "" {
		bq.EntityIDs = []string{q.EntityID}
	}
	res, err := s.queryRawPointsBatch(ctx, bq)
	if err != nil {
		return nil, err
	}
	pts := res[q.MetricName]
	if q.Offset > 0 {
		if q.Offset >= len(pts) {
			return []Point{}, nil
		}
		pts = pts[q.Offset:]
	}
	if q.Limit > 0 && q.Limit < len(pts) {
		pts = pts[:q.Limit]
	}
	return pts, nil
}

func (s *Store) queryRawPointsBatch(ctx context.Context, q BatchQuery) (map[string][]Point, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	metricSet := stringSet(q.MetricNames)
	entitySet := stringSet(q.EntityIDs)
	hasStart, hasEnd := !q.Start.IsZero(), !q.End.IsZero()
	var startMS, endMS int64
	if hasStart {
		startMS = q.Start.UTC().UnixMilli()
	}
	visibleCutoff := time.Now().UTC().UnixMilli() - DefaultRollupRawRetention.Milliseconds()
	if !hasStart || startMS < visibleCutoff {
		startMS = visibleCutoff
		hasStart = true
	}
	if hasEnd {
		endMS = q.End.UTC().UnixMilli()
	}

	type taggedPoint struct {
		pt       Point
		tagsHash string
	}
	matched := make(map[string][]taggedPoint, len(q.MetricNames))
	out := make(map[string][]Point, len(q.MetricNames))
	for _, name := range q.MetricNames {
		out[name] = []Point{}
	}

	s.rawMu.RLock()
	for rk, ser := range s.raw {
		if _, ok := metricSet[rk.metricName]; !ok {
			continue
		}
		if len(entitySet) > 0 {
			if _, ok := entitySet[rk.entityID]; !ok {
				continue
			}
		}
		if !tagsMatch(ser.tags, q.Tags) {
			continue
		}
		lo := 0
		if hasStart {
			lo = sort.Search(len(ser.samples), func(i int) bool { return ser.samples[i].ts >= startMS })
		}
		hi := len(ser.samples)
		if hasEnd {
			hi = sort.Search(len(ser.samples), func(i int) bool { return ser.samples[i].ts > endMS })
		}
		if lo >= hi {
			continue
		}
		var tagsCopy map[string]string
		if !q.OmitTags {
			tagsCopy = cloneStringMap(ser.tags)
		}
		var identity *SeriesIdentity
		if q.IncludeSeriesIdentity {
			identity = NewSeriesIdentity(rk.entityID, tagsCopy)
		}
		dst := matched[rk.metricName]
		for _, sm := range ser.samples[lo:hi] {
			var labels map[string]string
			if !q.OmitLabels {
				labels = cloneStringMap(sm.labels)
			}
			dst = append(dst, taggedPoint{
				pt: Point{
					MetricName:     rk.metricName,
					EntityID:       rk.entityID,
					Timestamp:      fromMillis(sm.ts),
					Value:          sm.val,
					Tags:           tagsCopy,
					Labels:         labels,
					SeriesIdentity: identity,
				},
				tagsHash: rk.tagsHash,
			})
		}
		matched[rk.metricName] = dst
	}
	s.rawMu.RUnlock()

	for name, items := range matched {
		slices.SortFunc(items, func(a, b taggedPoint) int {
			c := a.pt.Timestamp.Compare(b.pt.Timestamp)
			if c == 0 {
				c = cmp.Compare(a.pt.EntityID, b.pt.EntityID)
			}
			if c == 0 {
				c = cmp.Compare(a.tagsHash, b.tagsHash)
			}
			if q.Order == OrderDesc {
				return -c
			}
			return c
		})
		pts := make([]Point, len(items))
		for i, it := range items {
			pts[i] = it.pt
		}
		out[name] = pts
	}
	return out, nil
}

func (s *Store) deleteRawPoints(metricName, entityID string, tags map[string]string) int64 {
	s.rawMu.Lock()
	defer s.rawMu.Unlock()
	var deleted int64
	for rk, ser := range s.raw {
		if (metricName != "" && rk.metricName != metricName) ||
			(entityID != "" && rk.entityID != entityID) ||
			!tagsMatch(ser.tags, tags) {
			continue
		}
		deleted += int64(len(ser.samples))
		delete(s.raw, rk)
	}
	return deleted
}

func (s *Store) deleteRawBefore(metricName string, beforeMS int64) int64 {
	s.rawMu.Lock()
	defer s.rawMu.Unlock()
	var deleted int64
	for rk, ser := range s.raw {
		if metricName != "" && rk.metricName != metricName {
			continue
		}
		beforeLen := len(ser.samples)
		trimSeriesSamples(ser, beforeMS)
		deleted += int64(beforeLen - len(ser.samples))
		if len(ser.samples) == 0 {
			delete(s.raw, rk)
		}
	}
	return deleted
}

func tagsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func stringSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}
