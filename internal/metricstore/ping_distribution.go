package metricstore

import "math"

// The count, sum, sum of squares and last sample stay intact so raw
// aggregates and the failure markers on charts keep their original meaning.
func (st *rollupAggState) preparePingStats(loss *rollupAggState) {
	b := st.summary
	if b.min != -1 {
		return
	}
	if loss != nil {
		st.failed = pingLossCount(b, loss.summary)
	}
	if b.max == -1 {
		st.failed = int(b.count)
	} else if b.digest != nil {
		b.digest.excludeFailedPings(st.failed)
		if st.failed == 0 {
			st.failed = int(b.count) - int(b.digest.Count())
		}
	}
}

// pingLossCount checks that the paired series actually describes this bucket.
func pingLossCount(latency, loss *rollupBucket) int {
	if loss == nil || latency.count != loss.count || loss.sum <= 0 ||
		loss.sum > float64(latency.count) || math.Trunc(loss.sum) != loss.sum {
		return 0
	}
	return int(loss.sum)
}

// Strip the failure prefix from the query's own digest, never the hot or
// stored digest. Older rollups can have a centroid spanning the -1 boundary.
// Recover the remaining weight and mean, although the original individual
// latencies inside a compressed centroid cannot be reconstructed.
func (d *TDigest) excludeFailedPings(lost int) {
	if d == nil || d.min >= 0 {
		return
	}
	d.process()
	left := float64(lost)
	kept := d.centroids[:0]
	d.min, d.count = math.Inf(1), 0
	for _, c := range d.centroids {
		if c.mean == -1 {
			left = max(0, left-c.weight)
			continue
		}
		if left > 0 {
			n := min(left, c.weight)
			left -= n
			if n == c.weight {
				continue
			}
			c.mean = (c.mean*c.weight + n) / (c.weight - n)
			c.weight -= n
		}
		if c.mean < 0 {
			continue
		}
		d.min = min(d.min, c.mean)
		d.count += c.weight
		kept = append(kept, c)
	}
	d.centroids = kept
	d.processed = false
}

// AddPingDistribution merges a ping percentile point into a wider time
// window. Constant buckets have no stored digest and carry their full weight.
func (p AggregatePoint) AddPingDistribution(dst *TDigest) {
	if p.ValidCount() <= 0 || p.Value < 0 {
		return
	}
	if p.distribution != nil {
		dst.Merge(p.distribution)
	} else {
		dst.Add(p.Value, float64(p.ValidCount()))
	}
}

// PingPercentiles merges distributions, since an average of bucket quantiles
// is not a quantile of the full window.
func PingPercentiles(points []AggregatePoint) (*float64, *float64) {
	d := NewTDigest(defaultTDigestCompression)
	for _, p := range points {
		p.AddPingDistribution(d)
	}
	if d.Count() == 0 {
		return nil, nil
	}
	p50, p99 := d.PingQuantile(.50), d.PingQuantile(.99)
	return &p50, &p99
}

// PingQuantile uses probe ranks. A constant rollup with weight N occupies
// N consecutive ranks. Interpolate only between adjacent probes, rather
// than across the full distance between the two centroid midpoints.
func (d *TDigest) PingQuantile(q float64) float64 {
	if d == nil || d.count == 0 {
		return -1
	}
	d.process()
	rank := q*d.count - .5
	if rank <= 0 {
		return d.min
	}
	if rank >= d.count-1 {
		return d.max
	}
	var end float64
	for i, c := range d.centroids {
		end += c.weight
		if rank >= end {
			continue
		}
		if rank <= end-1 || i+1 == len(d.centroids) {
			return c.mean
		}
		return c.mean + (d.centroids[i+1].mean-c.mean)*(rank-(end-1))
	}
	return d.max
}
