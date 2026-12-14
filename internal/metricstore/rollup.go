package metricstore

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	coarseRollupGrace          = 10 * time.Minute
	rollupWriteBatchSize       = 60
	normalizedRollupColumnsSQL = "(series_id, resolution_id, label_id, bucket_milli, count, sum, sum_sq, min_val, max_val, first_val, first_ts_milli, last_val, last_ts_milli, digest, created_at_milli)"
)

type rollupKey struct {
	entityID   string
	tagsHash   string
	labelsHash string
	bucket     int64
}

type hotRollupKey struct {
	metricName string
	entityID   string
	tagsHash   string
	labelsHash string
	bucket     int64
}

type hotRollup struct {
	key     hotRollupKey
	bucket  *rollupBucket
	replace bool
}

type storedRollup struct {
	entityID   string
	bucket     int64
	bucketData *rollupBucket
}

type rollupBucket struct {
	count       int64
	sum, sumSq  float64
	min, max    float64
	firstVal    float64
	firstTS     int64
	lastVal     float64
	lastTS      int64
	digest      *TDigest
	compression float64
	noDigest    bool
	tagsHash    string
	tagsJSON    string
	labelsHash  string
	labelsJSON  string
}

func newRollupBucket(compression float64, includeDigest bool) *rollupBucket {
	if !includeDigest {
		return &rollupBucket{noDigest: true}
	}
	if compression <= 1 {
		compression = defaultTDigestCompression
	}
	return &rollupBucket{compression: compression}
}

func (b *rollupBucket) effectiveCompression() float64 {
	if b.compression <= 1 {
		return defaultTDigestCompression
	}
	return b.compression
}

func (b *rollupBucket) compactDigest() {
	if b == nil || b.digest == nil {
		return
	}
	if b.count == 0 || b.min == b.max {
		b.digest = nil
		return
	}
	b.digest.compact()
}

func (b *rollupBucket) clone(includeDigest bool) *rollupBucket {
	if b == nil {
		return nil
	}
	c := *b
	if includeDigest {
		c.noDigest = false
		c.digest = b.digest.clone()
	} else {
		c.noDigest = true
		c.digest = nil
	}
	return &c
}

func (b *rollupBucket) addPoint(value float64, tsMilli int64) {
	prevCount, prevMin := b.count, b.min
	if b.count == 0 {
		b.min, b.max = value, value
		b.firstVal, b.firstTS = value, tsMilli
		b.lastVal, b.lastTS = value, tsMilli
	} else {
		if value < b.min {
			b.min = value
		}
		if value > b.max {
			b.max = value
		}
		if tsMilli < b.firstTS {
			b.firstVal, b.firstTS = value, tsMilli
		}
		if tsMilli > b.lastTS {
			b.lastVal, b.lastTS = value, tsMilli
		}
	}
	b.count++
	b.sum += value
	b.sumSq += value * value
	if !b.noDigest {
		if b.digest != nil {
			b.digest.Add(value, 1)
		} else if b.min != b.max {
			b.digest = NewTDigest(b.effectiveCompression())
			if prevCount > 0 {
				b.digest.Add(prevMin, float64(prevCount))
			}
			b.digest.Add(value, 1)
		}
	}
}

func (b *rollupBucket) merge(o *rollupBucket) {
	if o == nil || o.count == 0 {
		return
	}
	b.mergeValues(o.count, o.sum, o.sumSq, o.min, o.max, o.firstVal, o.firstTS, o.lastVal, o.lastTS, o.digest)
}

func (b *rollupBucket) mergeValues(count int64, sum, sumSq, minVal, maxVal, firstVal float64, firstTS int64, lastVal float64, lastTS int64, digest *TDigest) {
	if count == 0 {
		return
	}
	prevCount, prevMin, prevMax := b.count, b.min, b.max
	if b.count == 0 {
		b.min, b.max = minVal, maxVal
		b.firstVal, b.firstTS = firstVal, firstTS
		b.lastVal, b.lastTS = lastVal, lastTS
	} else {
		if minVal < b.min {
			b.min = minVal
		}
		if maxVal > b.max {
			b.max = maxVal
		}
		if firstTS < b.firstTS {
			b.firstVal, b.firstTS = firstVal, firstTS
		}
		if lastTS > b.lastTS {
			b.lastVal, b.lastTS = lastVal, lastTS
		}
	}
	b.count += count
	b.sum += sum
	b.sumSq += sumSq
	if b.noDigest {
		return
	}
	if b.digest == nil && digest == nil {
		if b.min != b.max {
			b.digest = NewTDigest(b.effectiveCompression())
			if prevCount > 0 && prevMin == prevMax {
				b.digest.Add(prevMin, float64(prevCount))
			}
			if minVal == maxVal {
				b.digest.Add(minVal, float64(count))
			}
		}
		return
	}
	if b.digest == nil {
		comp := b.effectiveCompression()
		if comp == defaultTDigestCompression && digest != nil && digest.compression > 1 {
			comp = digest.compression
		}
		b.digest = NewTDigest(comp)
		if prevCount > 0 && prevMin == prevMax {
			b.digest.Add(prevMin, float64(prevCount))
		}
	}
	if digest != nil {
		b.digest.Merge(digest)
	} else if minVal == maxVal {
		b.digest.Add(minVal, float64(count))
	}
}

func (b *rollupBucket) encodedDigest() []byte {
	if b.count == 0 || b.min == b.max || b.digest == nil {
		return nil
	}
	return encodeStoredTDigest(b.digest)
}

func digestFromRollupLazy(count int64, minVal, maxVal float64, blob []byte) (*TDigest, error) {
	if len(blob) > 0 {
		return DecodeTDigest(blob)
	}
	if count == 0 || minVal == maxVal {
		return nil, nil
	}
	return nil, fmt.Errorf("metric: missing t-digest for rollup with %d samples", count)
}

func (b *rollupBucket) value(agg Aggregation) (float64, bool) {
	switch agg {
	case AggAvg:
		if b.count == 0 {
			return 0, true
		}
		return b.sum / float64(b.count), true
	case AggMin:
		return b.min, true
	case AggMax:
		return b.max, true
	case AggSum:
		return b.sum, true
	case AggCount:
		return float64(b.count), true
	case AggFirst:
		return b.firstVal, true
	case AggLast:
		return b.lastVal, true
	case AggStdDev:
		if b.count == 0 {
			return 0, true
		}
		mean := b.sum / float64(b.count)
		variance := max(0.0, b.sumSq/float64(b.count)-mean*mean)
		return math.Sqrt(variance), true
	case AggRate:
		return 0, false
	default:
		if frac, ok := parsePercentile(agg); ok {
			if b.count == 0 {
				return 0, true
			}
			if b.digest == nil {
				if b.min == b.max {
					return b.min, true
				}
				return 0, true
			}
			if b.digest.Count() == 0 {
				return 0, true
			}
			return b.digest.Quantile(frac), true
		}
		return 0, false
	}
}

type normalizedRollupRow struct {
	seriesID, resolutionID, labelID, bucketMilli int64
	count                                        int64
	sum, sumSq, min, max, firstVal, lastVal      float64
	firstTSMilli, lastTSMilli, createdAtMilli    int64
	digest                                       []byte
}

type rollupDictCache struct {
	series      map[string]int64
	labels      map[string]int64
	resolutions map[int64]int64
}

func newRollupDictCache() *rollupDictCache {
	return &rollupDictCache{
		series:      make(map[string]int64),
		labels:      make(map[string]int64),
		resolutions: make(map[int64]int64),
	}
}

func (c *rollupDictCache) seriesID(ctx context.Context, s *Store, tx *sql.Tx, metricName string, key rollupKey, tagsJSON string) (int64, error) {
	ck := metricName + "\x00" + key.entityID + "\x00" + key.tagsHash
	if id, ok := c.series[ck]; ok {
		return id, nil
	}
	if tagsJSON == "" {
		tagsJSON = emptyTagsJSON
	}
	d := s.cfg.Driver
	lookup := fmt.Sprintf("SELECT id FROM %s WHERE metric_name = %s AND entity_id = %s AND tags_hash = %s",
		s.tables.series, d.placeholder(1), d.placeholder(2), d.placeholder(3))
	var id int64
	if err := tx.QueryRowContext(ctx, lookup, metricName, key.entityID, key.tagsHash).Scan(&id); err == nil {
		c.series[ck] = id
		return id, nil
	} else if err != sql.ErrNoRows {
		return 0, err
	}
	vals := fmt.Sprintf("(%s, %s, %s, %s)", d.placeholder(1), d.placeholder(2), d.placeholder(3), d.jsonPlaceholder(4))
	if _, err := tx.ExecContext(ctx, d.insertIgnoreSQL(s.tables.series, "(metric_name, entity_id, tags_hash, tags)", vals),
		metricName, key.entityID, key.tagsHash, tagsJSON); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, lookup, metricName, key.entityID, key.tagsHash).Scan(&id); err != nil {
		return 0, err
	}
	c.series[ck] = id
	return id, nil
}

func (c *rollupDictCache) labelID(ctx context.Context, s *Store, tx *sql.Tx, hash, labelsJSON string) (int64, error) {
	if id, ok := c.labels[hash]; ok {
		return id, nil
	}
	if labelsJSON == "" {
		labelsJSON = emptyTagsJSON
	}
	d := s.cfg.Driver
	lookup := fmt.Sprintf("SELECT id FROM %s WHERE labels_hash = %s", s.tables.labels, d.placeholder(1))
	var id int64
	if err := tx.QueryRowContext(ctx, lookup, hash).Scan(&id); err == nil {
		c.labels[hash] = id
		return id, nil
	} else if err != sql.ErrNoRows {
		return 0, err
	}
	vals := fmt.Sprintf("(%s, %s)", d.placeholder(1), d.jsonPlaceholder(2))
	if _, err := tx.ExecContext(ctx, d.insertIgnoreSQL(s.tables.labels, "(labels_hash, labels)", vals), hash, labelsJSON); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, lookup, hash).Scan(&id); err != nil {
		return 0, err
	}
	c.labels[hash] = id
	return id, nil
}

func (c *rollupDictCache) resolutionID(ctx context.Context, s *Store, tx *sql.Tx, interval time.Duration) (int64, error) {
	milli := interval.Milliseconds()
	if id, ok := c.resolutions[milli]; ok {
		return id, nil
	}
	d := s.cfg.Driver
	lookup := fmt.Sprintf("SELECT id FROM %s WHERE resolution_milli = %s", s.tables.resolutions, d.placeholder(1))
	var id int64
	if err := tx.QueryRowContext(ctx, lookup, milli).Scan(&id); err == nil {
		c.resolutions[milli] = id
		return id, nil
	} else if err != sql.ErrNoRows {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, d.insertIgnoreSQL(s.tables.resolutions, "(resolution_milli)", "("+d.placeholder(1)+")"), milli); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, lookup, milli).Scan(&id); err != nil {
		return 0, err
	}
	c.resolutions[milli] = id
	return id, nil
}

func (s *Store) upsertNormalizedRollupRowsTx(ctx context.Context, rows []normalizedRollupRow, tx *sql.Tx) error {
	d := s.cfg.Driver
	for start := 0; start < len(rows); start += rollupWriteBatchSize {
		batch := rows[start:min(start+rollupWriteBatchSize, len(rows))]
		groups := make([]string, len(batch))
		args := make([]any, 0, len(batch)*15)
		ph := 1
		for i, row := range batch {
			vals := make([]string, 15)
			for j := range vals {
				vals[j] = d.placeholder(ph)
				ph++
			}
			groups[i] = "(" + strings.Join(vals, ", ") + ")"
			args = append(args,
				row.seriesID, row.resolutionID, row.labelID, row.bucketMilli,
				row.count, row.sum, row.sumSq, row.min, row.max,
				row.firstVal, row.firstTSMilli, row.lastVal, row.lastTSMilli,
				row.digest, row.createdAtMilli,
			)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s %s VALUES %s%s",
			s.tables.rollups, normalizedRollupColumnsSQL, strings.Join(groups, ", "), d.rollupUpsertSuffix()), args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) upsertBucketsTx(ctx context.Context, metricName string, interval time.Duration, buckets map[rollupKey]*rollupBucket, mergeExisting bool, cache *rollupDictCache, tx *sql.Tx) (int, error) {
	if len(buckets) == 0 {
		return 0, nil
	}
	keys := make([]rollupKey, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sortRollupKeys(keys)

	var existing map[rollupKey]*rollupBucket
	if mergeExisting {
		var err error
		existing, err = s.readExistingBucketsTx(ctx, metricName, interval, keys, buckets, cache, tx)
		if err != nil {
			return 0, err
		}
	}

	resID, err := cache.resolutionID(ctx, s, tx, interval)
	if err != nil {
		return 0, err
	}
	createdAt := timeMillis(time.Now())
	rows := make([]normalizedRollupRow, 0, len(keys))
	for _, k := range keys {
		b := buckets[k]
		k.bucket = normalizeBucketMillis(k.bucket)
		if b == nil || b.count == 0 {
			if err := s.deleteRollupBucketTx(ctx, metricName, interval, k, tx); err != nil {
				return 0, err
			}
			continue
		}
		if old := existing[k]; old != nil {
			old.merge(b)
			b = old
		}
		sid, err := cache.seriesID(ctx, s, tx, metricName, k, b.tagsJSON)
		if err != nil {
			return 0, err
		}
		lid, err := cache.labelID(ctx, s, tx, k.labelsHash, b.labelsJSON)
		if err != nil {
			return 0, err
		}
		rows = append(rows, normalizedRollupRow{
			seriesID: sid, resolutionID: resID, labelID: lid, bucketMilli: k.bucket,
			count: b.count, sum: b.sum, sumSq: b.sumSq, min: b.min, max: b.max,
			firstVal: b.firstVal, firstTSMilli: b.firstTS, lastVal: b.lastVal, lastTSMilli: b.lastTS,
			digest: b.encodedDigest(), createdAtMilli: createdAt,
		})
	}
	if err := s.upsertNormalizedRollupRowsTx(ctx, rows, tx); err != nil {
		return 0, err
	}
	return len(rows), nil
}

func (s *Store) readExistingBucketsTx(ctx context.Context, metricName string, interval time.Duration, keys []rollupKey, buckets map[rollupKey]*rollupBucket, cache *rollupDictCache, tx *sql.Tx) (map[rollupKey]*rollupBucket, error) {
	resID, err := cache.resolutionID(ctx, s, tx, interval)
	if err != nil {
		return nil, err
	}
	type batchKey struct {
		bucket int64
		labels string
	}
	groups := make(map[batchKey][]rollupKey)
	for _, k := range keys {
		bk := batchKey{bucket: normalizeBucketMillis(k.bucket), labels: k.labelsHash}
		groups[bk] = append(groups[bk], k)
	}
	d := s.cfg.Driver
	result := make(map[rollupKey]*rollupBucket)
	for bk, gkeys := range groups {
		seriesIDs := make([]int64, 0, len(gkeys))
		keyBySeries := make(map[int64]rollupKey, len(gkeys))
		for _, k := range gkeys {
			sid, err := cache.seriesID(ctx, s, tx, metricName, k, buckets[k].tagsJSON)
			if err != nil {
				return nil, err
			}
			seriesIDs = append(seriesIDs, sid)
			keyBySeries[sid] = k
		}
		lid, err := cache.labelID(ctx, s, tx, bk.labels, buckets[gkeys[0]].labelsJSON)
		if err != nil {
			return nil, err
		}
		for start := 0; start < len(seriesIDs); start += 500 {
			batch := seriesIDs[start:min(start+500, len(seriesIDs))]
			args := make([]any, 0, len(batch)+3)
			inClause := appendPlaceholders(d, &args, batch)
			args = append(args, resID, bk.bucket, lid)
			q := fmt.Sprintf(`SELECT r.series_id, r.count, r.sum, r.sum_sq, r.min_val, r.max_val, r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli, r.digest, s.tags, l.labels
				FROM %s r JOIN %s s ON s.id = r.series_id JOIN %s l ON l.id = r.label_id
				WHERE r.series_id IN (%s) AND r.resolution_id = %s AND r.bucket_milli = %s AND r.label_id = %s`,
				s.tables.rollups, s.tables.series, s.tables.labels, inClause,
				d.placeholder(len(batch)+1), d.placeholder(len(batch)+2), d.placeholder(len(batch)+3))
			rows, err := tx.QueryContext(ctx, q, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var sid, count, firstTS, lastTS int64
				var sum, sumSq, minV, maxV, firstV, lastV float64
				var digest []byte
				var tags, labels any
				if err := rows.Scan(&sid, &count, &sum, &sumSq, &minV, &maxV, &firstV, &firstTS, &lastV, &lastTS, &digest, &tags, &labels); err != nil {
					_ = rows.Close()
					return nil, err
				}
				tj, err := rawJSONToString(tags)
				if err != nil {
					_ = rows.Close()
					return nil, err
				}
				lj, err := rawJSONToString(labels)
				if err != nil {
					_ = rows.Close()
					return nil, err
				}
				dig, err := digestFromRollupLazy(count, minV, maxV, digest)
				if err != nil {
					_ = rows.Close()
					return nil, err
				}
				k := keyBySeries[sid]
				result[k] = &rollupBucket{
					count: count, sum: sum, sumSq: sumSq, min: minV, max: maxV,
					firstVal: firstV, firstTS: firstTS, lastVal: lastV, lastTS: lastTS,
					digest: dig, tagsHash: k.tagsHash, tagsJSON: tj, labelsHash: k.labelsHash, labelsJSON: lj,
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
		}
	}
	return result, nil
}

func (s *Store) deleteRollupBucketTx(ctx context.Context, metricName string, interval time.Duration, k rollupKey, tx *sql.Tx) error {
	d := s.cfg.Driver
	q := fmt.Sprintf(`DELETE FROM %s WHERE bucket_milli = %s
		AND resolution_id IN (SELECT id FROM %s WHERE resolution_milli = %s)
		AND series_id IN (SELECT id FROM %s WHERE metric_name = %s AND entity_id = %s AND tags_hash = %s)
		AND label_id IN (SELECT id FROM %s WHERE labels_hash = %s)`,
		s.tables.rollups, d.placeholder(1),
		s.tables.resolutions, d.placeholder(2),
		s.tables.series, d.placeholder(3), d.placeholder(4), d.placeholder(5),
		s.tables.labels, d.placeholder(6))
	_, err := tx.ExecContext(ctx, q, k.bucket, interval.Milliseconds(), metricName, k.entityID, k.tagsHash, k.labelsHash)
	return err
}

func (s *Store) writePreparedHotRollups(ctx context.Context, prepared []preparedPoint, now time.Time, rebuild map[hotRollupKey]struct{}) error {
	minuteMS := time.Minute.Milliseconds()
	comp := s.rollupPolicy().compression()
	if len(rebuild) > 0 {
		s.rollupViewMu.Lock()
		defer s.rollupViewMu.Unlock()
	}
	s.hotMu.Lock()
	for _, p := range prepared {
		k := hotRollupKey{p.metricName, p.entityID, p.tagsHash, p.labelsHash, bucketStartMillis(p.ts, minuteMS)}
		b := s.hot[k]
		if b == nil {
			b = newRollupBucket(comp, true)
			b.tagsHash, b.tagsJSON = p.tagsHash, p.tagsJSON
			b.labelsHash, b.labelsJSON = p.labelsHash, p.labelsJSON
			s.hot[k] = b
			if k.bucket < s.hotOldest {
				s.hotOldest = k.bucket
			}
		}
		b.addPoint(p.val, p.ts)
	}
	if len(rebuild) > 0 {
		s.rebuildHotRollupsLocked(rebuild, comp)
	}
	s.hotMu.Unlock()
	if len(rebuild) > 0 {
		_, err := s.flushClosedHotRollupsUnderView(ctx, now)
		return err
	}
	_, err := s.flushClosedHotRollups(ctx, now)
	return err
}

func (s *Store) rebuildHotRollupsLocked(keys map[hotRollupKey]struct{}, comp float64) {
	s.rawMu.RLock()
	defer s.rawMu.RUnlock()
	minuteMS := time.Minute.Milliseconds()
	for k := range keys {
		ser := s.raw[rawSeriesKey{k.metricName, k.entityID, k.tagsHash}]
		b := newRollupBucket(comp, true)
		b.tagsHash, b.labelsHash = k.tagsHash, k.labelsHash
		if ser != nil {
			b.tagsJSON = ser.tagsJSON
			lo := sort.Search(len(ser.samples), func(i int) bool { return ser.samples[i].ts >= k.bucket })
			hi := sort.Search(len(ser.samples), func(i int) bool { return ser.samples[i].ts >= k.bucket+minuteMS })
			for _, sm := range ser.samples[lo:hi] {
				if sm.labelsHash != k.labelsHash {
					continue
				}
				b.labelsJSON = sm.labelsJSON
				b.addPoint(sm.val, sm.ts)
			}
		}
		s.hot[k] = b
		s.hotReplace[k] = struct{}{}
		if k.bucket < s.hotOldest {
			s.hotOldest = k.bucket
		}
	}
}

func (s *Store) flushClosedHotRollups(ctx context.Context, now time.Time) (int, error) {
	s.rollupViewMu.Lock()
	defer s.rollupViewMu.Unlock()
	return s.flushClosedHotRollupsUnderView(ctx, now)
}

func (s *Store) flushClosedHotRollupsUnderView(ctx context.Context, now time.Time) (int, error) {
	currentBucket := bucketStartMillis(now.UTC().UnixMilli(), time.Minute.Milliseconds())
	s.hotMu.Lock()
	if s.hotOldest >= currentBucket {
		s.hotMu.Unlock()
		return 0, nil
	}
	closed := make([]hotRollup, 0)
	oldest := int64(math.MaxInt64)
	for k, b := range s.hot {
		if k.bucket >= currentBucket {
			oldest = min(oldest, k.bucket)
			continue
		}
		_, replace := s.hotReplace[k]
		delete(s.hot, k)
		delete(s.hotReplace, k)
		b.compactDigest()
		closed = append(closed, hotRollup{key: k, bucket: b, replace: replace})
	}
	s.hotOldest = oldest
	s.hotMu.Unlock()
	if len(closed) == 0 {
		return 0, nil
	}
	if err := s.persistHotRollups(ctx, closed); err != nil {
		s.restoreHotRollups(closed)
		return 0, err
	}
	return len(closed), nil
}

func (s *Store) FlushAllHot(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	return s.flushAllHotRollups(ctx)
}

func (s *Store) flushAllHotRollups(ctx context.Context) error {
	s.rollupViewMu.Lock()
	defer s.rollupViewMu.Unlock()
	s.hotMu.Lock()
	all := make([]hotRollup, 0, len(s.hot))
	for k, b := range s.hot {
		_, replace := s.hotReplace[k]
		delete(s.hot, k)
		delete(s.hotReplace, k)
		b.compactDigest()
		all = append(all, hotRollup{key: k, bucket: b, replace: replace})
	}
	s.hotOldest = math.MaxInt64
	s.hotMu.Unlock()
	if len(all) == 0 {
		return nil
	}
	if err := s.persistHotRollups(ctx, all); err != nil {
		s.restoreHotRollups(all)
		return err
	}
	return nil
}

func (s *Store) restoreHotRollups(closed []hotRollup) {
	s.hotMu.Lock()
	defer s.hotMu.Unlock()
	for _, item := range closed {
		cur, exists := s.hot[item.key]
		_, curReplaces := s.hotReplace[item.key]
		if !exists {
			s.hot[item.key] = item.bucket
			if item.key.bucket < s.hotOldest {
				s.hotOldest = item.key.bucket
			}
			if item.replace {
				s.hotReplace[item.key] = struct{}{}
			}
		} else if !curReplaces {
			if item.replace {
				item.bucket.merge(cur)
				s.hot[item.key] = item.bucket
				s.hotReplace[item.key] = struct{}{}
			} else {
				cur.merge(item.bucket)
			}
		}
	}
}

func (s *Store) persistHotRollups(ctx context.Context, closed []hotRollup) error {
	policy := s.rollupPolicy()
	if !policy.Enabled() {
		return nil
	}
	type perMetric struct {
		merge, replace map[rollupKey]*rollupBucket
	}
	byMetric := make(map[string]*perMetric)
	minBucket := int64(math.MaxInt64)
	for _, item := range closed {
		pm := byMetric[item.key.metricName]
		if pm == nil {
			pm = &perMetric{merge: make(map[rollupKey]*rollupBucket), replace: make(map[rollupKey]*rollupBucket)}
			byMetric[item.key.metricName] = pm
		}
		k := rollupKey{item.key.entityID, item.key.tagsHash, item.key.labelsHash, item.key.bucket}
		if item.key.bucket < minBucket {
			minBucket = item.key.bucket
		}
		if item.replace {
			pm.replace[k] = item.bucket
		} else {
			pm.merge[k] = item.bucket
		}
	}
	names := make([]string, 0, len(byMetric))
	for name := range byMetric {
		names = append(names, name)
	}
	sort.Strings(names)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cache := newRollupDictCache()
	finest := policy.Tiers[0].Interval
	for _, name := range names {
		pm := byMetric[name]
		if _, err := s.upsertBucketsTx(ctx, name, finest, pm.merge, true, cache, tx); err != nil {
			return err
		}
		if _, err := s.upsertBucketsTx(ctx, name, finest, pm.replace, false, cache, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if minBucket < math.MaxInt64 {
		s.rewindSealedCursor(minBucket)
	}
	return nil
}

func (s *Store) rewindSealedCursor(bucketMS int64) {
	s.sealedMu.Lock()
	defer s.sealedMu.Unlock()
	for interval, sealed := range s.sealedUpTo {
		parent := bucketStartMillis(bucketMS, interval.Milliseconds())
		if parent < sealed {
			s.sealedUpTo[interval] = parent
		}
	}
}

func (s *Store) resetSealedCursors() {
	s.sealedMu.Lock()
	clear(s.sealedUpTo)
	s.sealedMu.Unlock()
}

func (s *Store) deleteHotRollups(metricName, entityID string, tags map[string]string, cutoff *time.Time) (int64, error) {
	s.hotMu.Lock()
	defer s.hotMu.Unlock()
	var cutoffMS int64
	if cutoff != nil {
		cutoffMS = cutoff.UTC().UnixMilli()
	}
	var matched []hotRollupKey
	for k, b := range s.hot {
		if (metricName != "" && k.metricName != metricName) ||
			(entityID != "" && k.entityID != entityID) ||
			(cutoff != nil && k.bucket >= cutoffMS) {
			continue
		}
		if len(tags) > 0 {
			bt, err := decodeMapString(b.tagsJSON)
			if err != nil {
				return 0, err
			}
			if !tagsMatch(bt, tags) {
				continue
			}
		}
		matched = append(matched, k)
	}
	for _, k := range matched {
		delete(s.hot, k)
		delete(s.hotReplace, k)
	}
	return int64(len(matched)), nil
}

// Flush persists closed 1-minute buckets and trims the 10-minute raw window.
func (s *Store) Flush(ctx context.Context, now time.Time) (int, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	now = now.UTC()
	s.trimRawWindow(now)
	return s.flushClosedHotRollups(ctx, now)
}

// FlushCoarse seals closed coarser rollup tiers (5m -> 1h -> 24h) directly from
// persisted finer tiers once the 10-minute late-arrival grace window has passed.
// Already-sealed coarse buckets remain immutable.
func (s *Store) FlushCoarse(ctx context.Context, now time.Time) (int, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	policy := s.rollupPolicy()
	if len(policy.Tiers) < 2 {
		return 0, nil
	}

	s.coarseMu.Lock()
	defer s.coarseMu.Unlock()

	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return 0, err
	}
	// Map each metric name to its allowed tier intervals under withMetricRetention.
	allowedTiers := make(map[string]map[time.Duration]bool, len(defs))
	for _, def := range defs {
		if def.RetentionDays <= 0 {
			continue
		}
		mp := policy.withMetricRetention(time.Duration(def.RetentionDays) * 24 * time.Hour)
		m := make(map[time.Duration]bool, len(mp.Tiers))
		for _, tr := range mp.Tiers {
			m[tr.Interval] = true
		}
		allowedTiers[def.Name] = m
	}

	seriesMetric, err := s.loadSeriesMetricMap(ctx)
	if err != nil {
		return 0, err
	}

	d := s.cfg.Driver
	comp := policy.compression()
	nowMS := now.UTC().UnixMilli()
	totalWritten := 0

	for i := 1; i < len(policy.Tiers); i++ {
		childInterval := policy.Tiers[i-1].Interval
		parentInterval := policy.Tiers[i].Interval
		parentMS := parentInterval.Milliseconds()
		sealEnd := bucketStartMillis(nowMS-coarseRollupGrace.Milliseconds(), parentMS)

		s.sealedMu.Lock()
		scanFrom, hasCursor := s.sealedUpTo[parentInterval]
		s.sealedMu.Unlock()
		if hasCursor && scanFrom >= sealEnd {
			continue
		}
		if !hasCursor {
			scanFrom = -1 << 62
		}

		childResID, ok, err := s.lookupResolutionID(ctx, childInterval)
		if err != nil {
			return totalWritten, err
		}
		if !ok {
			s.setSealedCursor(parentInterval, sealEnd)
			continue
		}

		candidates := make(map[coarseCellKey]struct{})
		minParent, maxParent := int64(math.MaxInt64), int64(math.MinInt64)
		cRows, err := s.db.QueryContext(ctx, fmt.Sprintf(
			"SELECT series_id, label_id, bucket_milli FROM %s WHERE resolution_id = %s AND bucket_milli >= %s AND bucket_milli < %s",
			s.tables.rollups, d.placeholder(1), d.placeholder(2), d.placeholder(3)),
			childResID, scanFrom, sealEnd)
		if err != nil {
			return totalWritten, err
		}
		for cRows.Next() {
			var sid, lid, b int64
			if err := cRows.Scan(&sid, &lid, &b); err != nil {
				_ = cRows.Close()
				return totalWritten, err
			}
			mName := seriesMetric[sid]
			if !allowedTiers[mName][parentInterval] {
				continue
			}
			pb := bucketStartMillis(b, parentMS)
			if pb+parentMS > sealEnd {
				continue
			}
			candidates[coarseCellKey{sid, lid, pb}] = struct{}{}
			if pb < minParent {
				minParent = pb
			}
			if pb > maxParent {
				maxParent = pb
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return totalWritten, err
		}
		_ = cRows.Close()

		if len(candidates) == 0 {
			s.setSealedCursor(parentInterval, sealEnd)
			continue
		}

		if parentResID, hasParent, err := s.lookupResolutionID(ctx, parentInterval); err != nil {
			return totalWritten, err
		} else if hasParent {
			pRows, err := s.db.QueryContext(ctx, fmt.Sprintf(
				"SELECT series_id, label_id, bucket_milli FROM %s WHERE resolution_id = %s AND bucket_milli >= %s AND bucket_milli <= %s",
				s.tables.rollups, d.placeholder(1), d.placeholder(2), d.placeholder(3)),
				parentResID, minParent, maxParent)
			if err != nil {
				return totalWritten, err
			}
			for pRows.Next() {
				var sid, lid, pb int64
				if err := pRows.Scan(&sid, &lid, &pb); err != nil {
					_ = pRows.Close()
					return totalWritten, err
				}
				delete(candidates, coarseCellKey{sid, lid, pb})
			}
			if err := pRows.Err(); err != nil {
				_ = pRows.Close()
				return totalWritten, err
			}
			_ = pRows.Close()
		}

		if len(candidates) == 0 {
			s.setSealedCursor(parentInterval, sealEnd)
			continue
		}

		// Recompute tight child scan bounds from remaining unsealed candidates.
		minP, maxP := int64(math.MaxInt64), int64(math.MinInt64)
		for ck := range candidates {
			minP = min(minP, ck.parentBucket)
			maxP = max(maxP, ck.parentBucket)
		}

		agg := make(map[coarseCellKey]*rollupBucket, len(candidates))
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT series_id, label_id, bucket_milli, count, sum, sum_sq, min_val, max_val, first_val, first_ts_milli, last_val, last_ts_milli, digest
			 FROM %s WHERE resolution_id = %s AND bucket_milli >= %s AND bucket_milli < %s ORDER BY bucket_milli ASC`,
			s.tables.rollups, d.placeholder(1), d.placeholder(2), d.placeholder(3)),
			childResID, minP, maxP+parentMS)
		if err != nil {
			return totalWritten, err
		}
		for rows.Next() {
			var sid, lid, bucket, count, firstTS, lastTS int64
			var sum, sumSq, minV, maxV, firstV, lastV float64
			var digestBlob []byte
			if err := rows.Scan(&sid, &lid, &bucket, &count, &sum, &sumSq, &minV, &maxV, &firstV, &firstTS, &lastV, &lastTS, &digestBlob); err != nil {
				_ = rows.Close()
				return totalWritten, err
			}
			ck := coarseCellKey{sid, lid, bucketStartMillis(bucket, parentMS)}
			if _, ok := candidates[ck]; !ok {
				continue
			}
			dig, err := digestFromRollupLazy(count, minV, maxV, digestBlob)
			if err != nil {
				_ = rows.Close()
				return totalWritten, err
			}
			b := agg[ck]
			if b == nil {
				b = newRollupBucket(comp, true)
				agg[ck] = b
			}
			b.mergeValues(count, sum, sumSq, minV, maxV, firstV, firstTS, lastV, lastTS, dig)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return totalWritten, err
		}
		_ = rows.Close()

		if len(agg) > 0 {
			written, err := s.commitCoarseRollupBatch(ctx, parentInterval, agg)
			if err != nil {
				return totalWritten, err
			}
			totalWritten += written
		}
		s.setSealedCursor(parentInterval, sealEnd)
	}
	return totalWritten, nil
}

type coarseCellKey struct {
	seriesID, labelID, parentBucket int64
}

func (s *Store) commitCoarseRollupBatch(ctx context.Context, parentInterval time.Duration, agg map[coarseCellKey]*rollupBucket) (int, error) {
	createdAt := timeMillis(time.Now())
	outRows := make([]normalizedRollupRow, 0, len(agg))
	for ck, b := range agg {
		b.compactDigest()
		outRows = append(outRows, normalizedRollupRow{
			seriesID: ck.seriesID, labelID: ck.labelID, bucketMilli: ck.parentBucket,
			count: b.count, sum: b.sum, sumSq: b.sumSq, min: b.min, max: b.max,
			firstVal: b.firstVal, firstTSMilli: b.firstTS, lastVal: b.lastVal, lastTSMilli: b.lastTS,
			digest: b.encodedDigest(), createdAtMilli: createdAt,
		})
	}
	slices.SortFunc(outRows, func(a, b normalizedRollupRow) int {
		if c := cmp.Compare(a.bucketMilli, b.bucketMilli); c != 0 {
			return c
		}
		if c := cmp.Compare(a.seriesID, b.seriesID); c != 0 {
			return c
		}
		return cmp.Compare(a.labelID, b.labelID)
	})

	s.rollupViewMu.Lock()
	defer s.rollupViewMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	cache := newRollupDictCache()
	parentResID, err := cache.resolutionID(ctx, s, tx, parentInterval)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	for i := range outRows {
		outRows[i].resolutionID = parentResID
	}
	if err := s.upsertNormalizedRollupRowsTx(ctx, outRows, tx); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(outRows), nil
}

func (s *Store) setSealedCursor(interval time.Duration, sealEnd int64) {
	s.sealedMu.Lock()
	s.sealedUpTo[interval] = sealEnd
	s.sealedMu.Unlock()
}

func (s *Store) loadSeriesMetricMap(ctx context.Context) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, metric_name FROM "+s.tables.series)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		m[id] = name
	}
	return m, rows.Err()
}

// Compact flushes closed minute buckets, seals due coarse buckets, and enforces retention.
func (s *Store) Compact(ctx context.Context, now time.Time) (int, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	written, err := s.Flush(ctx, now)
	if err != nil {
		return 0, err
	}
	coarse, err := s.FlushCoarse(ctx, now)
	if err != nil {
		return written, err
	}
	if _, err := s.CleanupExpired(ctx, now); err != nil {
		return written + coarse, err
	}
	return written + coarse, nil
}

// ReplaceRollupPoints idempotently imports pre-aggregated representative values
// into the configured tiers up through interval.
func (s *Store) ReplaceRollupPoints(ctx context.Context, interval time.Duration, points []Point) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	policy := s.rollupPolicy()
	if !s.hasRollupTier(interval) {
		return fmt.Errorf("%w: rollup interval %s is not configured", ErrInvalidArgument, interval)
	}
	if len(points) == 0 {
		return nil
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	points, err := s.filterDisabledMetricPoints(ctx, points)
	if err != nil || len(points) == 0 {
		return err
	}
	prepared, err := preparePoints(points)
	if err != nil {
		return err
	}
	tiers := make([]time.Duration, 0, len(policy.Tiers))
	for _, tr := range policy.Tiers {
		if tr.Interval <= interval {
			tiers = append(tiers, tr.Interval)
		}
	}
	type importGroup struct {
		metricName string
		interval   time.Duration
		buckets    map[rollupKey]*rollupBucket
	}
	groups := make(map[string]*importGroup)
	for _, p := range prepared {
		for _, tr := range tiers {
			k := rollupKey{p.entityID, p.tagsHash, p.labelsHash, bucketStartMillis(p.ts, tr.Milliseconds())}
			gk := p.metricName + "\x00" + tr.String()
			g := groups[gk]
			if g == nil {
				g = &importGroup{metricName: p.metricName, interval: tr, buckets: make(map[rollupKey]*rollupBucket)}
				groups[gk] = g
			}
			if _, exists := g.buckets[k]; exists {
				return fmt.Errorf("%w: duplicate pre-aggregated point for metric %q at %s", ErrInvalidArgument, p.metricName, fromMillis(k.bucket))
			}
			b := newRollupBucket(policy.compression(), true)
			b.tagsHash, b.tagsJSON, b.labelsHash, b.labelsJSON = p.tagsHash, p.tagsJSON, p.labelsHash, p.labelsJSON
			b.addPoint(p.val, p.ts)
			g.buckets[k] = b
		}
	}
	gkeys := make([]string, 0, len(groups))
	for k := range groups {
		gkeys = append(gkeys, k)
	}
	sort.Strings(gkeys)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cache := newRollupDictCache()
	for _, gk := range gkeys {
		g := groups[gk]
		if _, err := s.upsertBucketsTx(ctx, g.metricName, g.interval, g.buckets, false, cache, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.resetSealedCursors()
	return nil
}

// RebuildCoarserRollups recomputes every configured tier coarser than source.
func (s *Store) RebuildCoarserRollups(ctx context.Context, source time.Duration) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	policy := s.rollupPolicy()
	srcIdx := -1
	for i, tr := range policy.Tiers {
		if tr.Interval == source {
			srcIdx = i
			break
		}
	}
	if srcIdx < 0 {
		return fmt.Errorf("%w: source rollup interval %s is not configured", ErrInvalidArgument, source)
	}
	if srcIdx == len(policy.Tiers)-1 {
		return nil
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()
	defs, err := s.ListMetrics(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cache := newRollupDictCache()
	comp := policy.compression()
	for _, def := range defs {
		rows, err := s.scanRollupRowsTx(ctx, tx, def.Name, source)
		if err != nil {
			return err
		}
		current := make(map[rollupKey]*rollupBucket, len(rows))
		for _, row := range rows {
			current[rollupKey{row.entityID, row.bucketData.tagsHash, row.bucketData.labelsHash, row.bucket}] = row.bucketData
		}
		for _, tr := range policy.Tiers[srcIdx+1:] {
			next := make(map[rollupKey]*rollupBucket, len(current))
			for k, src := range current {
				ck := rollupKey{k.entityID, k.tagsHash, k.labelsHash, bucketStartMillis(k.bucket, tr.Interval.Milliseconds())}
				b := next[ck]
				if b == nil {
					b = newRollupBucket(comp, true)
					b.tagsHash, b.tagsJSON, b.labelsHash, b.labelsJSON = src.tagsHash, src.tagsJSON, src.labelsHash, src.labelsJSON
					next[ck] = b
				}
				b.merge(src)
			}
			current = next
			if _, err := s.upsertBucketsTx(ctx, def.Name, tr.Interval, current, false, cache, tx); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) scanRollupRowsTx(ctx context.Context, tx *sql.Tx, metricName string, interval time.Duration) ([]storedRollup, error) {
	d := s.cfg.Driver
	q := fmt.Sprintf(`SELECT s.entity_id, s.tags_hash, s.tags, l.labels_hash, l.labels, r.bucket_milli, r.count, r.sum, r.sum_sq, r.min_val, r.max_val, r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli, r.digest
		FROM %s r JOIN %s s ON s.id = r.series_id JOIN %s d ON d.id = r.resolution_id JOIN %s l ON l.id = r.label_id
		WHERE s.metric_name = %s AND d.resolution_milli = %s ORDER BY r.bucket_milli ASC`,
		s.tables.rollups, s.tables.series, s.tables.resolutions, s.tables.labels, d.placeholder(1), d.placeholder(2))
	rows, err := tx.QueryContext(ctx, q, metricName, interval.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedRollup
	for rows.Next() {
		var entityID, tagsHash, labelsHash string
		var rawTags, rawLabels any
		var bucket, count, firstTS, lastTS int64
		var sum, sumSq, minV, maxV, firstV, lastV float64
		var digest []byte
		if err := rows.Scan(&entityID, &tagsHash, &rawTags, &labelsHash, &rawLabels, &bucket, &count, &sum, &sumSq, &minV, &maxV, &firstV, &firstTS, &lastV, &lastTS, &digest); err != nil {
			return nil, err
		}
		tj, err := rawJSONToString(rawTags)
		if err != nil {
			return nil, err
		}
		lj, err := rawJSONToString(rawLabels)
		if err != nil {
			return nil, err
		}
		dig, err := digestFromRollupLazy(count, minV, maxV, digest)
		if err != nil {
			return nil, err
		}
		out = append(out, storedRollup{
			entityID: entityID, bucket: bucket,
			bucketData: &rollupBucket{
				count: count, sum: sum, sumSq: sumSq, min: minV, max: maxV,
				firstVal: firstV, firstTS: firstTS, lastVal: lastV, lastTS: lastTS,
				digest: dig, tagsHash: tagsHash, tagsJSON: tj, labelsHash: labelsHash, labelsJSON: lj,
			},
		})
	}
	return out, rows.Err()
}

// ExportRollups streams all persisted rollups for one metric in batches.
func (s *Store) ExportRollups(ctx context.Context, metricName string, batchSize int, consume func([]PersistedRollup) error) (int64, error) {
	if err := s.ensureOpen(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(metricName) == "" || consume == nil {
		return 0, fmt.Errorf("%w: metric name and consumer are required", ErrInvalidArgument)
	}
	if batchSize <= 0 {
		batchSize = 500
	}
	rows, err := s.reader().QueryContext(ctx, fmt.Sprintf(`SELECT
		s.entity_id, s.tags, l.labels, d.resolution_milli, r.bucket_milli,
		r.count, r.sum, r.sum_sq, r.min_val, r.max_val,
		r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli,
		r.digest, r.created_at_milli
		FROM %s r JOIN %s s ON s.id = r.series_id JOIN %s d ON d.id = r.resolution_id JOIN %s l ON l.id = r.label_id
		WHERE s.metric_name = %s ORDER BY r.series_id, r.resolution_id, r.label_id, r.bucket_milli`,
		s.tables.rollups, s.tables.series, s.tables.resolutions, s.tables.labels, s.cfg.Driver.placeholder(1)), metricName)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	batch := make([]PersistedRollup, 0, batchSize)
	var total int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := consume(batch); err != nil {
			return err
		}
		total += int64(len(batch))
		batch = batch[:0]
		return nil
	}
	for rows.Next() {
		var row PersistedRollup
		var rawTags, rawLabels any
		var resMS, bucketMS, firstMS, lastMS, createdMS int64
		if err := rows.Scan(&row.EntityID, &rawTags, &rawLabels, &resMS, &bucketMS,
			&row.Count, &row.Sum, &row.SumSq, &row.Min, &row.Max,
			&row.FirstValue, &firstMS, &row.LastValue, &lastMS, &row.Digest, &createdMS); err != nil {
			return total, err
		}
		row.MetricName = metricName
		row.Resolution = time.Duration(resMS) * time.Millisecond
		row.Bucket, row.FirstTime, row.LastTime, row.CreatedAt = fromMillis(bucketMS), fromMillis(firstMS), fromMillis(lastMS), fromMillis(createdMS)
		if row.Tags, err = decodeMap(rawTags); err != nil {
			return total, err
		}
		if row.Labels, err = decodeMap(rawLabels); err != nil {
			return total, err
		}
		row.Digest = append([]byte(nil), row.Digest...)
		batch = append(batch, row)
		if len(batch) == batchSize {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return total, err
	}
	return total, flush()
}

// ImportRollups idempotently writes rollups exported by ExportRollups.
func (s *Store) ImportRollups(ctx context.Context, rollups []PersistedRollup) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if len(rollups) == 0 {
		return nil
	}
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cache := newRollupDictCache()
	rows := make([]normalizedRollupRow, 0, len(rollups))
	for i, r := range rollups {
		if err := validatePersistedRollup(r); err != nil {
			return fmt.Errorf("rollup %d: %w", i, err)
		}
		th, tj, err := tagsFingerprint(r.Tags)
		if err != nil {
			return err
		}
		lh, lj, err := tagsFingerprint(r.Labels)
		if err != nil {
			return err
		}
		k := rollupKey{r.EntityID, th, lh, r.Bucket.UTC().UnixMilli()}
		sid, err := cache.seriesID(ctx, s, tx, r.MetricName, k, tj)
		if err != nil {
			return err
		}
		lid, err := cache.labelID(ctx, s, tx, lh, lj)
		if err != nil {
			return err
		}
		rid, err := cache.resolutionID(ctx, s, tx, r.Resolution)
		if err != nil {
			return err
		}
		var digest []byte
		if r.Min != r.Max {
			d, err := DecodeTDigest(r.Digest)
			if err != nil {
				return fmt.Errorf("rollup %d: decode digest: %w", i, err)
			}
			digest = encodeStoredTDigest(d)
		}
		rows = append(rows, normalizedRollupRow{
			seriesID: sid, resolutionID: rid, labelID: lid, bucketMilli: k.bucket,
			count: r.Count, sum: r.Sum, sumSq: r.SumSq, min: r.Min, max: r.Max,
			firstVal: r.FirstValue, firstTSMilli: timeMillis(r.FirstTime),
			lastVal: r.LastValue, lastTSMilli: timeMillis(r.LastTime),
			digest: digest, createdAtMilli: timeMillis(r.CreatedAt),
		})
	}
	if err := s.upsertNormalizedRollupRowsTx(ctx, rows, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.resetSealedCursors()
	return nil
}

func validatePersistedRollup(r PersistedRollup) error {
	if strings.TrimSpace(r.MetricName) == "" || strings.TrimSpace(r.EntityID) == "" {
		return fmt.Errorf("%w: metric name and entity id are required", ErrInvalidArgument)
	}
	if r.Resolution < time.Millisecond || r.Resolution%time.Millisecond != 0 {
		return fmt.Errorf("%w: rollup interval %s must use whole milliseconds", ErrInvalidArgument, r.Resolution)
	}
	if r.Count <= 0 || r.Min > r.Max {
		return fmt.Errorf("%w: invalid rollup aggregate", ErrInvalidArgument)
	}
	for _, v := range [...]float64{r.Sum, r.SumSq, r.Min, r.Max, r.FirstValue, r.LastValue} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%w: non-finite rollup aggregate", ErrInvalidArgument)
		}
	}
	if r.Bucket.IsZero() || r.FirstTime.IsZero() || r.LastTime.IsZero() || r.CreatedAt.IsZero() || r.FirstTime.After(r.LastTime) {
		return fmt.Errorf("%w: invalid rollup timestamps", ErrInvalidArgument)
	}
	if r.Min != r.Max {
		if len(r.Digest) == 0 {
			return fmt.Errorf("%w: non-constant rollup digest is required", ErrInvalidArgument)
		}
		if _, err := DecodeTDigest(r.Digest); err != nil {
			return fmt.Errorf("decode rollup digest: %w", err)
		}
	}
	return nil
}

func (s *Store) hasRollupTier(interval time.Duration) bool {
	for _, tr := range s.rollupPolicy().Tiers {
		if tr.Interval == interval {
			return true
		}
	}
	return false
}

func sortRollupKeys(keys []rollupKey) {
	slices.SortFunc(keys, func(a, b rollupKey) int {
		if c := cmp.Compare(a.bucket, b.bucket); c != 0 {
			return c
		}
		if c := cmp.Compare(a.entityID, b.entityID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.tagsHash, b.tagsHash); c != 0 {
			return c
		}
		return cmp.Compare(a.labelsHash, b.labelsHash)
	})
}
