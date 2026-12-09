package metric

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"time"
)

const coarseRollupGrace = 10 * time.Minute

// SQLite's default variable limit is 999; each normalized rollup row binds
// fifteen values, so keep one batched upsert comfortably below that limit.
const coarseRollupWriteBatchSize = 60

// coarseRollupKey identifies one unsealed materialized parent. Its children
// are retained independently so a late minute replacement can overwrite one
// child without attempting to subtract a t-digest contribution.
type coarseRollupKey struct {
	metricName string
	interval   time.Duration
	rollupKey
}

type coarseRollup struct {
	// higher lists the active tiers above interval, nearest first.
	higher        []time.Duration
	children      map[rollupKey]*rollupBucket
	acc           *rollupBucket
	childInterval time.Duration
	mergedMask    uint64
	mergedBuckets map[int64]struct{}
}

func (r *coarseRollup) childSlot(parentBucket, childBucket int64) (uint, bool) {
	step := r.childInterval.Milliseconds()
	if step <= 0 {
		return 0, false
	}
	delta := childBucket - parentBucket
	if delta < 0 || delta%step != 0 {
		return 0, false
	}
	slot := delta / step
	if slot >= 64 {
		return 0, false
	}
	return uint(slot), true
}

func (r *coarseRollup) isMerged(parentBucket, childBucket int64) bool {
	if slot, ok := r.childSlot(parentBucket, childBucket); ok {
		return r.mergedMask&(1<<slot) != 0
	}
	if r.mergedBuckets == nil {
		return false
	}
	_, ok := r.mergedBuckets[childBucket]
	return ok
}

func (r *coarseRollup) markMerged(parentBucket, childBucket int64) {
	if slot, ok := r.childSlot(parentBucket, childBucket); ok {
		r.mergedMask |= 1 << slot
		return
	}
	if r.mergedBuckets == nil {
		r.mergedBuckets = make(map[int64]struct{})
	}
	r.mergedBuckets[childBucket] = struct{}{}
}

type closedCoarseRollup struct {
	key           coarseRollupKey
	bucket        *rollupBucket
	higher        []time.Duration
	children      map[rollupKey]*rollupBucket
	acc           *rollupBucket
	childInterval time.Duration
	mergedMask    uint64
	mergedBuckets map[int64]struct{}
}

func (s *Store) addMinuteParents(metricName string, policy RollupPolicy, minute map[rollupKey]*rollupBucket, now time.Time) {
	if len(policy.Tiers) < 2 || len(minute) == 0 {
		return
	}
	interval := policy.Tiers[1].Interval
	eligible := make(map[rollupKey]*rollupBucket, len(minute))
	for key, bucket := range minute {
		parentStart := bucketStartMillis(key.bucket, interval.Milliseconds())
		if parentStart+interval.Milliseconds()+coarseRollupGrace.Milliseconds() <= now.UTC().UnixMilli() {
			// A parent that has already sealed must remain immutable. The minute
			// row still records the late sample, but it is deliberately not fed
			// back into a persisted coarse bucket.
			continue
		}
		eligible[key] = bucket
	}
	if len(eligible) == 0 {
		return
	}
	higher := make([]time.Duration, 0, len(policy.Tiers)-2)
	for _, tier := range policy.Tiers[2:] {
		higher = append(higher, tier.Interval)
	}
	s.addCoarseChildren(metricName, interval, higher, eligible, false, 0)
}

func (s *Store) addCoarseChildren(metricName string, interval time.Duration, higher []time.Duration, children map[rollupKey]*rollupBucket, immutable bool, childInterval time.Duration) {
	if interval <= 0 || len(children) == 0 {
		return
	}
	s.coarseMu.Lock()
	defer s.coarseMu.Unlock()
	compression := s.rollupPolicy().compression()
	for childKey, child := range children {
		parentKey := coarseRollupKey{
			metricName: metricName,
			interval:   interval,
			rollupKey: rollupKey{
				entityID: childKey.entityID, tagsHash: childKey.tagsHash, labelsHash: childKey.labelsHash,
				bucket: bucketStartMillis(childKey.bucket, interval.Milliseconds()),
			},
		}
		if immutable {
			if child == nil || child.count == 0 {
				continue
			}
			parent := s.coarse[parentKey]
			if parent == nil {
				parent = &coarseRollup{
					higher:        append([]time.Duration(nil), higher...),
					childInterval: childInterval,
					acc:           newRollupBucket(compression),
				}
				s.coarse[parentKey] = parent
				s.noteCoarseCloseLocked(parentKey)
			}
			if parent.isMerged(parentKey.bucket, childKey.bucket) {
				continue
			}
			if parent.acc.count == 0 {
				parent.acc.tagsHash, parent.acc.tagsJSON = child.tagsHash, child.tagsJSON
				parent.acc.labelsHash, parent.acc.labelsJSON = child.labelsHash, child.labelsJSON
			}
			parent.acc.mergeStored(child)
			parent.acc.compactDigest()
			parent.markMerged(parentKey.bucket, childKey.bucket)
			continue
		}
		if child == nil || child.count == 0 {
			// A late raw replacement can move an observation to a different
			// label set. Remove its stale child before staging the replacement;
			// skipping it would leave the old digest in the eventual parent.
			if parent := s.coarse[parentKey]; parent != nil {
				delete(parent.children, childKey)
				if len(parent.children) == 0 {
					delete(s.coarse, parentKey)
				}
			}
			continue
		}
		parent := s.coarse[parentKey]
		if parent == nil {
			parent = &coarseRollup{
				higher:   append([]time.Duration(nil), higher...),
				children: make(map[rollupKey]*rollupBucket),
			}
			s.coarse[parentKey] = parent
			s.noteCoarseCloseLocked(parentKey)
		}
		cloned := child.clone(true)
		cloned.compactDigest()
		parent.children[childKey] = cloned
	}
}

// flushClosedCoarseRollups persists only parents whose end is outside the
// late-arrival window. It flushes one tier at a time so a sealed child can feed
// the next parent without any periodic rewrite of that parent.
func (s *Store) flushClosedCoarseRollups(ctx context.Context, now time.Time) (int, error) {
	s.rollupViewMu.Lock()
	defer s.rollupViewMu.Unlock()
	return s.flushClosedCoarseRollupsUnderView(ctx, now)
}

func (s *Store) flushClosedCoarseRollupsUnderView(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC()
	written := 0
	for {
		closed := s.takeClosedCoarseRollups(now)
		if len(closed) == 0 {
			return written, nil
		}
		sealed, err := s.filterClosedCoarseRollups(ctx, closed)
		if err != nil {
			s.restoreClosedCoarseRollups(closed)
			return written, err
		}
		if len(sealed) == 0 {
			continue
		}
		n, err := s.persistClosedCoarseRollups(ctx, sealed)
		if err != nil {
			s.restoreClosedCoarseRollups(sealed)
			return written, err
		}
		written += n
		for _, item := range sealed {
			if len(item.higher) == 0 {
				continue
			}
			s.addCoarseChildren(item.key.metricName, item.higher[0], item.higher[1:], map[rollupKey]*rollupBucket{
				item.key.rollupKey: item.bucket,
			}, true, item.key.interval)
		}
	}
}

func (s *Store) filterClosedCoarseRollups(ctx context.Context, closed []closedCoarseRollup) ([]closedCoarseRollup, error) {
	policies := make(map[string]RollupPolicy)
	filtered := make([]closedCoarseRollup, 0, len(closed))
	for _, item := range closed {
		policy, ok := policies[item.key.metricName]
		if !ok {
			var err error
			policy, err = s.metricRollupPolicy(ctx, item.key.metricName)
			if err != nil {
				return nil, err
			}
			policies[item.key.metricName] = policy
		}
		for _, tier := range policy.Tiers {
			if tier.Interval == item.key.interval {
				filtered = append(filtered, item)
				break
			}
		}
	}
	return filtered, nil
}

func (s *Store) takeClosedCoarseRollups(now time.Time) []closedCoarseRollup {
	s.coarseMu.Lock()
	defer s.coarseMu.Unlock()
	nowMilli := now.UnixMilli()
	if s.coarseNextClose > nowMilli {
		return nil
	}
	var interval time.Duration
	nextClose := int64(math.MaxInt64)
	for key := range s.coarse {
		if closeAt := coarseCloseAt(key); closeAt > nowMilli {
			nextClose = min(nextClose, closeAt)
			continue
		}
		if interval == 0 || key.interval < interval {
			interval = key.interval
		}
	}
	if interval == 0 {
		s.coarseNextClose = nextClose
		return nil
	}
	// coarseNextClose stays <= now: closable parents of coarser tiers remain
	// and the caller takes them on its next pass.
	closed := make([]closedCoarseRollup, 0)
	for key, parent := range s.coarse {
		if key.interval != interval || coarseCloseAt(key) > nowMilli {
			continue
		}
		if parent.acc != nil {
			if parent.acc.count != 0 {
				parent.acc.compactDigest()
				closed = append(closed, closedCoarseRollup{
					key:           key,
					bucket:        parent.acc,
					higher:        append([]time.Duration(nil), parent.higher...),
					acc:           parent.acc,
					childInterval: parent.childInterval,
					mergedMask:    parent.mergedMask,
					mergedBuckets: parent.mergedBuckets,
				})
			}
			delete(s.coarse, key)
			continue
		}
		bucket := newRollupBucket(s.rollupPolicy().compression())
		childKeys := make([]rollupKey, 0, len(parent.children))
		for childKey := range parent.children {
			childKeys = append(childKeys, childKey)
		}
		sortRollupKeys(childKeys)
		for _, childKey := range childKeys {
			bucket.mergeStored(parent.children[childKey])
		}
		if bucket.count != 0 {
			bucket.compactDigest()
			bucket.tagsHash, bucket.tagsJSON = key.tagsHash, parent.children[childKeys[0]].tagsJSON
			bucket.labelsHash, bucket.labelsJSON = key.labelsHash, parent.children[childKeys[0]].labelsJSON
			closed = append(closed, closedCoarseRollup{
				key: key, bucket: bucket, higher: append([]time.Duration(nil), parent.higher...), children: parent.children,
			})
		}
		delete(s.coarse, key)
	}
	return closed
}

// coarseCloseAt is when a parent leaves its late-arrival window.
func coarseCloseAt(key coarseRollupKey) int64 {
	return key.bucket + key.interval.Milliseconds() + coarseRollupGrace.Milliseconds()
}

// noteCoarseCloseLocked keeps coarseNextClose a lower bound after inserting
// a parent. The caller must hold coarseMu.
func (s *Store) noteCoarseCloseLocked(key coarseRollupKey) {
	if closeAt := coarseCloseAt(key); closeAt < s.coarseNextClose {
		s.coarseNextClose = closeAt
	}
}

func (s *Store) restoreClosedCoarseRollups(closed []closedCoarseRollup) {
	s.coarseMu.Lock()
	defer s.coarseMu.Unlock()
	for _, item := range closed {
		if _, exists := s.coarse[item.key]; exists {
			continue
		}
		s.noteCoarseCloseLocked(item.key)
		s.coarse[item.key] = &coarseRollup{
			higher:        append([]time.Duration(nil), item.higher...),
			children:      item.children,
			acc:           item.acc,
			childInterval: item.childInterval,
			mergedMask:    item.mergedMask,
			mergedBuckets: item.mergedBuckets,
		}
	}
}

func (s *Store) persistClosedCoarseRollups(ctx context.Context, closed []closedCoarseRollup) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	byMetric := make(map[string]map[time.Duration]map[rollupKey]*rollupBucket)
	for _, item := range closed {
		byInterval := byMetric[item.key.metricName]
		if byInterval == nil {
			byInterval = make(map[time.Duration]map[rollupKey]*rollupBucket)
			byMetric[item.key.metricName] = byInterval
		}
		buckets := byInterval[item.key.interval]
		if buckets == nil {
			buckets = make(map[rollupKey]*rollupBucket)
			byInterval[item.key.interval] = buckets
		}
		buckets[item.key.rollupKey] = item.bucket
	}

	names := make([]string, 0, len(byMetric))
	for name := range byMetric {
		names = append(names, name)
	}
	sort.Strings(names)
	written := 0
	for _, name := range names {
		cache := newRollupDictionaryCache()
		intervals := make([]time.Duration, 0, len(byMetric[name]))
		for interval := range byMetric[name] {
			intervals = append(intervals, interval)
		}
		sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
		for _, interval := range intervals {
			n, err := s.upsertClosedCoarseBucketsTx(ctx, name, interval, byMetric[name][interval], cache, tx)
			if err != nil {
				return written, err
			}
			written += n
		}
	}
	if err := tx.Commit(); err != nil {
		return written, err
	}
	return written, nil
}

// upsertClosedCoarseBucketsTx writes a fully sealed parent exactly once. It
// intentionally bypasses the minute-tier read/merge path: a parent cannot be
// incrementally updated after this point, and re-reading it would reintroduce
// the avoidable I/O this accumulator exists to remove.
func (s *Store) upsertClosedCoarseBucketsTx(ctx context.Context, metricName string, interval time.Duration, buckets map[rollupKey]*rollupBucket, cache *rollupDictionaryCache, tx *sql.Tx) (int, error) {
	if len(buckets) == 0 {
		return 0, nil
	}
	keys := make([]rollupKey, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	sortRollupKeys(keys)
	rows := make([]normalizedRollupRow, 0, len(keys))
	for _, key := range keys {
		bucket := buckets[key]
		key.bucket = normalizeBucketMillis(key.bucket)
		seriesID, err := cache.seriesID(ctx, s, tx, metricName, key, bucket.tagsJSON)
		if err != nil {
			return 0, err
		}
		labelID, err := cache.labelID(ctx, s, tx, key.labelsHash, bucket.labelsJSON)
		if err != nil {
			return 0, err
		}
		resolutionID, err := cache.resolutionID(ctx, s, tx, interval)
		if err != nil {
			return 0, err
		}
		rows = append(rows, normalizedRollupRow{
			seriesID: seriesID, resolutionID: resolutionID, labelID: labelID,
			bucketMilli: key.bucket, count: bucket.count, sum: bucket.sum, sumSq: bucket.sumSq,
			min: bucket.min, max: bucket.max, firstVal: bucket.firstVal, firstTSMilli: bucket.firstTS,
			lastVal: bucket.lastVal, lastTSMilli: bucket.lastTS, digest: bucket.encodedDigest(),
			createdAtMilli: timeMillis(time.Now()),
		})
	}
	for start := 0; start < len(rows); start += coarseRollupWriteBatchSize {
		end := start + coarseRollupWriteBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		if err := s.upsertNormalizedRollupRowsTx(ctx, rows[start:end], tx); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// FlushAllHot persists every active in-memory minute bucket without closing
// the Store. Reload calls it before opening a replacement Store against the
// same database so the replacement can hydrate complete unsealed coarse buckets.
func (s *Store) FlushAllHot(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	return s.flushAllHotRollups(ctx)
}

// hydrateUnsealedCoarseRollups rebuilds in-memory unsealed coarse rollup
// parents from already-persisted finer buckets in the database. This prevents
// history gaps across process restarts and Store rebuild reloads without
// double-counting already-sealed parents.
func (s *Store) hydrateUnsealedCoarseRollups(ctx context.Context, now time.Time) (int, error) {
	policy := s.rollupPolicy()
	if len(policy.Tiers) < 2 {
		return 0, nil
	}
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return 0, err
	}
	metricPolicies := make(map[string]RollupPolicy, len(defs))
	for _, def := range defs {
		if def.RetentionDays <= 0 {
			continue
		}
		metricPolicies[def.Name] = policy.withMetricRetention(time.Duration(def.RetentionDays) * 24 * time.Hour)
	}
	if len(metricPolicies) == 0 {
		return 0, nil
	}

	now = now.UTC()
	nowMilli := now.UnixMilli()
	graceMilli := coarseRollupGrace.Milliseconds()
	restored := 0

	for tierIdx := 1; tierIdx < len(policy.Tiers); tierIdx++ {
		fineInterval := policy.Tiers[tierIdx-1].Interval
		coarseInterval := policy.Tiers[tierIdx].Interval
		coarseMilli := coarseInterval.Milliseconds()
		if coarseMilli <= 0 {
			continue
		}

		fineResID, ok, err := s.lookupResolutionID(ctx, fineInterval)
		if err != nil {
			return restored, err
		}
		if !ok {
			continue
		}

		minParentBucket := bucketStartMillis(nowMilli-coarseMilli-graceMilli, coarseMilli)
		if minParentBucket+coarseMilli+graceMilli <= nowMilli {
			minParentBucket += coarseMilli
		}

		// Record parents already persisted in DB so we never re-stage or
		// duplicate a previously sealed coarse bucket.
		persistedParents := make(map[coarseRollupKey]struct{})
		if coarseResID, hasCoarse, err := s.lookupResolutionID(ctx, coarseInterval); err != nil {
			return restored, err
		} else if hasCoarse {
			pRows, err := s.reader().QueryContext(
				ctx,
				`SELECT s.metric_name, s.entity_id, s.tags_hash, l.labels_hash, r.bucket_milli
				 FROM `+s.tables.rollups+` r
				 JOIN `+s.tables.series+` s ON s.id = r.series_id
				 JOIN `+s.tables.labels+` l ON l.id = r.label_id
				 WHERE r.resolution_id = `+s.dialect.placeholder(1)+` AND r.bucket_milli >= `+s.dialect.placeholder(2),
				coarseResID, minParentBucket,
			)
			if err != nil {
				return restored, err
			}
			for pRows.Next() {
				var metricName, entityID, tagsHash, labelsHash string
				var bucketMilli int64
				if err := pRows.Scan(&metricName, &entityID, &tagsHash, &labelsHash, &bucketMilli); err != nil {
					pRows.Close()
					return restored, err
				}
				persistedParents[coarseRollupKey{
					metricName: metricName,
					interval:   coarseInterval,
					rollupKey: rollupKey{
						entityID:   entityID,
						tagsHash:   tagsHash,
						labelsHash: labelsHash,
						bucket:     bucketMilli,
					},
				}] = struct{}{}
			}
			pErr := pRows.Err()
			pRows.Close()
			if pErr != nil {
				return restored, pErr
			}
		}

		rows, err := s.reader().QueryContext(
			ctx,
			`SELECT s.metric_name, s.entity_id, s.tags_hash, s.tags, l.labels_hash, l.labels,
			        r.bucket_milli, r.count, r.sum, r.sum_sq, r.min_val, r.max_val,
			        r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli, r.digest
			 FROM `+s.tables.rollups+` r
			 JOIN `+s.tables.series+` s ON s.id = r.series_id
			 JOIN `+s.tables.labels+` l ON l.id = r.label_id
			 WHERE r.resolution_id = `+s.dialect.placeholder(1)+` AND r.bucket_milli >= `+s.dialect.placeholder(2)+` AND r.bucket_milli <= `+s.dialect.placeholder(3),
			fineResID, minParentBucket, nowMilli,
		)
		if err != nil {
			return restored, err
		}

		for rows.Next() {
			var metricName, entityID, tagsHash, labelsHash string
			var tagsRaw, labelsRaw any
			var bucketMilli, count, firstTS, lastTS int64
			var sum, sumSq, minVal, maxVal, firstVal, lastVal float64
			var digestBytes []byte
			if err := rows.Scan(
				&metricName, &entityID, &tagsHash, &tagsRaw, &labelsHash, &labelsRaw,
				&bucketMilli, &count, &sum, &sumSq, &minVal, &maxVal,
				&firstVal, &firstTS, &lastVal, &lastTS, &digestBytes,
			); err != nil {
				rows.Close()
				return restored, err
			}
			if count <= 0 {
				continue
			}
			mp, ok := metricPolicies[metricName]
			if !ok {
				continue
			}
			higher, enabled := coarseHigherTiers(mp, coarseInterval)
			if !enabled {
				continue
			}
			parentBucket := bucketStartMillis(bucketMilli, coarseMilli)
			if parentBucket+coarseMilli+graceMilli <= nowMilli {
				continue
			}
			parentKey := coarseRollupKey{
				metricName: metricName,
				interval:   coarseInterval,
				rollupKey: rollupKey{
					entityID:   entityID,
					tagsHash:   tagsHash,
					labelsHash: labelsHash,
					bucket:     parentBucket,
				},
			}
			if _, exists := persistedParents[parentKey]; exists {
				continue
			}
			tagsJSON, err := rawJSONToString(tagsRaw)
			if err != nil {
				rows.Close()
				return restored, err
			}
			labelsJSON, err := rawJSONToString(labelsRaw)
			if err != nil {
				rows.Close()
				return restored, err
			}
			d, err := digestFromRollupLazy(count, minVal, maxVal, digestBytes)
			if err != nil {
				rows.Close()
				return restored, err
			}
			childKey := rollupKey{
				entityID:   entityID,
				tagsHash:   tagsHash,
				labelsHash: labelsHash,
				bucket:     bucketMilli,
			}
			child := &rollupBucket{
				count: count, sum: sum, sumSq: sumSq,
				min: minVal, max: maxVal,
				firstVal: firstVal, firstTS: firstTS,
				lastVal: lastVal, lastTS: lastTS,
				digest:     d,
				tagsHash:   tagsHash,
				tagsJSON:   tagsJSON,
				labelsHash: labelsHash,
				labelsJSON: labelsJSON,
			}
			s.addCoarseChildren(metricName, coarseInterval, higher, map[rollupKey]*rollupBucket{
				childKey: child,
			}, tierIdx >= 2, fineInterval)
			restored++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return restored, err
		}
		rows.Close()
	}
	return restored, nil
}

func coarseHigherTiers(policy RollupPolicy, coarseInterval time.Duration) ([]time.Duration, bool) {
	for i, tier := range policy.Tiers {
		if tier.Interval != coarseInterval {
			continue
		}
		higher := make([]time.Duration, 0, len(policy.Tiers)-i-1)
		for _, next := range policy.Tiers[i+1:] {
			higher = append(higher, next.Interval)
		}
		return higher, true
	}
	return nil, false
}

// FlushCoarse seals due in-memory parent buckets. It is primarily called by
// the scheduled compactor so a series that stops reporting still closes.
func (s *Store) FlushCoarse(ctx context.Context, now time.Time) (int, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	return s.flushClosedCoarseRollups(ctx, now)
}

func (s *Store) metricRollupPolicyTx(ctx context.Context, metricName string, tx *sql.Tx) (RollupPolicy, error) {
	var retentionDays int
	err := tx.QueryRowContext(ctx, "SELECT retention_days FROM "+s.tables.definitions+" WHERE name = "+s.dialect.placeholder(1), metricName).Scan(&retentionDays)
	if err != nil {
		return RollupPolicy{}, err
	}
	if retentionDays <= 0 {
		return RollupPolicy{}, nil
	}
	return s.rollupPolicy().withMetricRetention(time.Duration(retentionDays) * 24 * time.Hour), nil
}

func (s *Store) metricRollupPolicy(ctx context.Context, metricName string) (RollupPolicy, error) {
	var retentionDays int
	err := s.reader().QueryRowContext(ctx, "SELECT retention_days FROM "+s.tables.definitions+" WHERE name = "+s.dialect.placeholder(1), metricName).Scan(&retentionDays)
	if err == sql.ErrNoRows {
		// Preserve AggregateRollup's historical empty-result behavior for an
		// unknown metric rather than turning a read into an ErrNotFound.
		return s.rollupPolicy(), nil
	}
	if err != nil {
		return RollupPolicy{}, err
	}
	if retentionDays <= 0 {
		return RollupPolicy{}, nil
	}
	return s.rollupPolicy().withMetricRetention(time.Duration(retentionDays) * 24 * time.Hour), nil
}

func (s *Store) deleteCoarseRollups(metricName string) {
	_, _ = s.deleteCoarseRollupsMatching(metricName, "", nil)
}

func (s *Store) deleteCoarseRollupsMatching(metricName, entityID string, tags map[string]string) (int64, error) {
	s.coarseMu.Lock()
	defer s.coarseMu.Unlock()
	var deleted int64
	for key := range s.coarse {
		if metricName != "" && key.metricName != metricName {
			continue
		}
		if entityID != "" && key.entityID != entityID {
			continue
		}
		parent := s.coarse[key]
		if parent.acc != nil {
			if len(tags) == 0 {
				deleted++
				delete(s.coarse, key)
				continue
			}
			_, matched, err := matchRawTags(parent.acc.tagsJSON, tags)
			if err != nil {
				return deleted, err
			}
			if matched {
				delete(s.coarse, key)
				deleted++
			}
			continue
		}
		if len(tags) == 0 {
			deleted += int64(len(parent.children))
			delete(s.coarse, key)
			continue
		}
		for childKey, child := range parent.children {
			_, matched, err := matchRawTags(child.tagsJSON, tags)
			if err != nil {
				return deleted, err
			}
			if matched {
				delete(parent.children, childKey)
				deleted++
			}
		}
		if len(parent.children) == 0 {
			delete(s.coarse, key)
		}
	}
	return deleted, nil
}
