package metric

import (
	"fmt"
	"math"
	"time"
)

// RollupTier describes one downsampled resolution: observations (or the next
// finer tier) are aggregated into buckets Interval wide, and those buckets are
// kept for Retention. A policy lists tiers from finest to coarsest, e.g.
//
//	1m kept 7d  ->  5m kept 30d  ->  1h kept 1y
//
// As data ages it falls off the finer tiers and survives only in coarser ones,
// so storage shrinks with age — the "data gets sparser as it gets older"
// behavior of a downsampling TSDB.
//
// RollupTier 描述一个降采样分辨率：观测值（或下一层更细的层级）会被聚合进
// Interval 宽的桶，而这些桶会保留 Retention。策略会按从细到粗排列层级，例如：
//
//	1m 保留 7d  ->  5m 保留 30d  ->  1h 保留 1y
//
// 随着数据变旧，它会从更细层级中过期，只在更粗层级中保留下来，因此存储量会随
// 数据年龄下降，也就是降采样 TSDB 中“数据越旧越稀疏”的行为。
type RollupTier struct {
	// Interval is the bucket width for this rollup tier.
	//
	// Interval 是该 rollup 层的桶宽。
	Interval time.Duration `json:"interval"`
	// Retention is how long buckets in this tier are kept.
	//
	// Retention 是该层桶的保留时间。
	Retention time.Duration `json:"retention"`
}

// RollupPolicy is the retention ladder for materialized rollups.
//
// RollupPolicy 描述逐级变粗的 rollup 层；Compact 会物化这些层并执行保留窗口。
type RollupPolicy struct {
	// RawRetention is retained for configuration compatibility. Exact samples
	// always live in memory for ten minutes and are never persisted; samples
	// older than one minute use lossless byte encoding to reduce memory use.
	//
	// RawRetention 仅为配置兼容保留；精确样本固定在内存中保留十分钟，超过一分钟的样本使用无损字节编码降低内存占用。
	RawRetention time.Duration `json:"raw_retention"`
	// Tiers are ordered finest-first. Each Interval must be a positive integer
	// multiple of the previous tier's Interval (so a coarse bucket is composed
	// of whole finer buckets), and each Retention must be >= the previous
	// tier's Retention (coarse data outlives fine data).
	//
	// Tiers 按从细到粗排序。每个 Interval 必须是前一层 Interval 的正整数倍
	// （这样粗桶由完整细桶组成），每个 Retention 必须 >= 前一层 Retention
	// （粗数据比细数据活得更久）。
	Tiers []RollupTier `json:"tiers"`
	// Compression tunes the per-bucket t-digest (size vs. percentile accuracy).
	// <=1 uses the package default.
	//
	// Compression 调整每个桶的 t-digest（大小与百分位精度之间的取舍）。
	// <=1 时使用包默认值。
	Compression float64 `json:"compression"`
}

// Enabled reports whether the policy actually defines any rollup tiers.
//
// Enabled 表示策略是否实际定义了 rollup 层级。
func (p RollupPolicy) Enabled() bool { return len(p.Tiers) > 0 }

// compression returns the effective t-digest compression for a rollup policy.
//
// compression 返回 rollup 策略实际使用的 t-digest 压缩参数。
func (p RollupPolicy) compression() float64 {
	if p.Compression <= 1 {
		return defaultTDigestCompression
	}
	return p.Compression
}

// withMetricRetention applies the metric definition's retention to a rollup
// policy. Fine tiers keep their configured short windows, while the final tier
// follows the metric so definitions are never capped by a store-wide setting.
// Coarser tiers that do not extend retention are omitted because their buckets
// can be derived from the retained finer tier on demand.
func (p RollupPolicy) withMetricRetention(retention time.Duration) RollupPolicy {
	if retention <= 0 || len(p.Tiers) == 0 {
		return p
	}

	out := p
	out.Tiers = make([]RollupTier, 0, len(p.Tiers))
	for i, tier := range p.Tiers {
		if i == len(p.Tiers)-1 {
			tier.Retention = retention
		} else if tier.Retention > retention {
			tier.Retention = retention
		}
		if len(out.Tiers) > 0 && tier.Retention <= out.Tiers[len(out.Tiers)-1].Retention {
			continue
		}
		out.Tiers = append(out.Tiers, tier)
	}
	return out
}

// Validate enforces the structural rules that make cascading composition and
// retention well-defined.
//
// Validate 检查策略结构是否满足级联合成和保留语义所需的约束。
func (p RollupPolicy) Validate() error {
	if len(p.Tiers) == 0 {
		return nil // a store with no tiers simply does no rollup work
	}
	if p.RawRetention < 0 {
		return fmt.Errorf("%w: raw retention cannot be negative", ErrInvalidArgument)
	}
	var prev RollupTier
	for i, tr := range p.Tiers {
		if tr.Interval <= 0 {
			return fmt.Errorf("%w: tier %d interval must be positive", ErrInvalidArgument, i)
		}
		if tr.Retention <= 0 {
			return fmt.Errorf("%w: tier %d retention must be positive", ErrInvalidArgument, i)
		}
		if i == 0 && tr.Interval != time.Minute {
			return fmt.Errorf("%w: finest rollup tier must use a one-minute interval", ErrInvalidArgument)
		}
		if i > 0 {
			if tr.Interval <= prev.Interval {
				return fmt.Errorf("%w: tier %d interval must be larger than tier %d", ErrInvalidArgument, i, i-1)
			}
			if tr.Interval%prev.Interval != 0 {
				return fmt.Errorf("%w: tier %d interval must be a multiple of tier %d interval", ErrInvalidArgument, i, i-1)
			}
			if tr.Retention < prev.Retention {
				return fmt.Errorf("%w: tier %d retention must be >= tier %d retention", ErrInvalidArgument, i, i-1)
			}
		}
		prev = tr
	}
	return nil
}

// rollupBucket is the in-memory accumulator for one (metric, entity,
// resolution, bucket) cell. It carries exactly the summaries that can be
// re-aggregated losslessly when composing coarser tiers — count/sum/sumSq for
// avg & population stddev, min/max, first/last by timestamp — plus a t-digest
// so arbitrary percentiles survive downsampling with bounded error.
//
// rollupBucket 是单个（指标、实体、分辨率、桶）单元的内存累加器。它只携带在
// 合成更粗层级时可无损重新聚合的摘要：用于平均值和总体标准差的 count/sum/sumSq，
// min/max，按时间记录的 first/last，外加一个 t-digest，让任意百分位能以
// 有界误差在降采样后保留下来。
type rollupBucket struct {
	// count is the total number of raw points represented.
	//
	// count 是该桶代表的原始点总数。
	count int64
	// sum is the sum of represented values.
	//
	// sum 是该桶代表值的总和。
	sum float64
	// sumSq is the sum of squared values for population stddev.
	//
	// sumSq 是用于总体标准差的平方和。
	sumSq float64
	// min is the minimum represented value.
	//
	// min 是该桶代表的最小值。
	min float64
	// max is the maximum represented value.
	//
	// max 是该桶代表的最大值。
	max float64
	// firstVal is the value with the earliest timestamp.
	//
	// firstVal 是时间戳最早的值。
	firstVal float64
	// firstTS is the earliest Unix-millisecond timestamp.
	//
	// firstTS 是最早时间戳的毫秒值。
	firstTS int64
	// lastVal is the value with the latest timestamp.
	//
	// lastVal 是时间戳最晚的值。
	lastVal float64
	// lastTS is the latest Unix-millisecond timestamp.
	//
	// lastTS 是最晚时间戳的毫秒值。
	lastTS int64
	// digest estimates percentiles for represented values.
	//
	// digest 用于估算该桶代表值的百分位。
	digest      *TDigest
	compression float64
	noDigest    bool
	// tagsHash carries the stable tag-set fingerprint for this rollup cell.
	//
	// tagsHash 携带该 rollup 单元的稳定标签集合指纹。
	tagsHash string
	// tagsJSON carries the canonical tag map written back to the tags column.
	//
	// tagsJSON 携带写回 tags 列的规范标签 map。
	tagsJSON   string
	labelsHash string
	labelsJSON string
}

// newRollupBucket creates an empty rollup accumulator.
//
// newRollupBucket 创建一个空的 rollup 累加器。
func newRollupBucket(compression float64) *rollupBucket {
	return newRollupBucketWithDigest(compression, true)
}

// newRollupBucketWithDigest creates a query or compaction accumulator. Query
// paths only need the digest for percentile aggregations.
func newRollupBucketWithDigest(compression float64, includeDigest bool) *rollupBucket {
	if !includeDigest {
		return &rollupBucket{noDigest: true}
	}
	if compression <= 1 {
		compression = defaultTDigestCompression
	}
	return &rollupBucket{
		compression: compression,
	}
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
	cloned := *b
	if includeDigest {
		cloned.noDigest = false
		cloned.digest = b.digest.clone()
	} else {
		cloned.noDigest = true
		cloned.digest = nil
	}
	return &cloned
}

// addPoint folds a raw observation into the bucket.
//
// addPoint 将一个原始观测值合入当前桶。
func (b *rollupBucket) addPoint(value float64, tsMilli int64) {
	prevCount := b.count
	prevMin := b.min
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

// mergeStored folds a finer rollup row (already-summarized) into this coarser
// bucket. This is the cascade step: tier i+1 buckets are built by merging the
// tier i rows they span.
//
// mergeStored 将一个已汇总的细层 rollup 行合入当前更粗桶。这是级联步骤：
// tier i+1 的桶通过合并其覆盖的 tier i 行构建。
func (b *rollupBucket) mergeStored(o *rollupBucket) {
	if o == nil || o.count == 0 {
		return
	}
	prevCount, prevMin, prevMax := b.count, b.min, b.max
	if b.count == 0 {
		b.min, b.max = o.min, o.max
		b.firstVal, b.firstTS = o.firstVal, o.firstTS
		b.lastVal, b.lastTS = o.lastVal, o.lastTS
	} else {
		if o.min < b.min {
			b.min = o.min
		}
		if o.max > b.max {
			b.max = o.max
		}
		if o.firstTS < b.firstTS {
			b.firstVal, b.firstTS = o.firstVal, o.firstTS
		}
		if o.lastTS > b.lastTS {
			b.lastVal, b.lastTS = o.lastVal, o.lastTS
		}
	}
	b.count += o.count
	b.sum += o.sum
	b.sumSq += o.sumSq
	if b.noDigest {
		return
	}
	if b.digest == nil && o.digest == nil {
		if b.min != b.max {
			b.digest = NewTDigest(b.effectiveCompression())
			if prevCount > 0 && prevMin == prevMax {
				b.digest.Add(prevMin, float64(prevCount))
			}
			if o.min == o.max {
				b.digest.Add(o.min, float64(o.count))
			}
		}
		return
	}
	if b.digest == nil {
		comp := b.effectiveCompression()
		if comp == defaultTDigestCompression && o.digest != nil && o.digest.compression > 1 {
			comp = o.digest.compression
		}
		b.digest = NewTDigest(comp)
		if prevCount > 0 && prevMin == prevMax {
			b.digest.Add(prevMin, float64(prevCount))
		}
	}
	if o.digest != nil {
		b.digest.Merge(o.digest)
	} else if o.min == o.max {
		b.digest.Add(o.min, float64(o.count))
	}
}

// encodedDigest omits the sketch only for a constant bucket. For any count, a
// min/max pair exactly represents a distribution when both values are equal;
// non-constant two-sample buckets still need their digest for percentiles.
func (b *rollupBucket) encodedDigest() []byte {
	if b.count == 0 || b.min == b.max {
		return nil
	}
	if b.digest == nil {
		return nil
	}
	return encodeStoredTDigest(b.digest)
}

// digestFromRollup reconstructs an omitted constant-bucket sketch exactly. An
// absent sketch for a non-constant bucket is invalid: it would make percentile
// reads silently return a fabricated value.
func digestFromRollup(count int64, min, max float64, blob []byte, compression float64) (*TDigest, error) {
	if len(blob) > 0 {
		return DecodeTDigest(blob)
	}
	digest := NewTDigest(compression)
	switch {
	case count == 0:
		return digest, nil
	case min == max:
		digest.Add(min, float64(count))
		return digest, nil
	default:
		return nil, fmt.Errorf("metric: missing t-digest for rollup with %d samples", count)
	}
}

// digestFromRollupLazy omits constant-bucket TDigest allocations for callers
// that materialize constant percentiles lazily from count/min/max.
func digestFromRollupLazy(count int64, min, max float64, blob []byte) (*TDigest, error) {
	if len(blob) > 0 {
		return DecodeTDigest(blob)
	}
	if count == 0 || min == max {
		return nil, nil
	}
	return nil, fmt.Errorf("metric: missing t-digest for rollup with %d samples", count)
}

// value computes the requested aggregation from the bucket summaries. ok=false
// means the aggregation is not derivable from a rollup (only AggRate, which
// needs the ordered raw series).
//
// value 从桶摘要中计算请求的聚合值；ok=false 表示该聚合无法由 rollup 推导
// （目前主要是需要有序原始序列的 AggRate）。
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
		variance := b.sumSq/float64(b.count) - mean*mean
		if variance < 0 {
			variance = 0 // floating-point guard
		}
		return math.Sqrt(variance), true
	case AggRate:
		return 0, false // rate needs the ordered raw series; not in a rollup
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
