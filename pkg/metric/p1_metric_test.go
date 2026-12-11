package metric

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestLazyTDigestConstantAndMixedMerges(t *testing.T) {
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()

	// Single constant bucket stays nil digest yet answers percentiles & encodes nil.
	c1 := newRollupBucket(30)
	for i := 0; i < 10; i++ {
		c1.addPoint(42, ts+int64(i)*1000)
	}
	if c1.digest != nil {
		t.Fatalf("expected constant bucket digest to remain nil")
	}
	if p95, ok := c1.value(AggP95); !ok || p95 != 42 {
		t.Fatalf("constant bucket p95 = (%v, %v), want (42, true)", p95, ok)
	}
	if blob := c1.encodedDigest(); blob != nil {
		t.Fatalf("expected constant encodedDigest=nil, got len=%d", len(blob))
	}
	if d, err := digestFromRollupLazy(10, 42, 42, nil); err != nil || d != nil {
		t.Fatalf("digestFromRollupLazy constant = (%v, %v), want (nil, nil)", d, err)
	}
	if d, err := digestFromRollup(10, 42, 42, nil, 30); err != nil || d == nil || d.Count() != 10 {
		t.Fatalf("digestFromRollup constant = (%v, %v), want 10-weight digest", d, err)
	}

	// Second constant bucket with different value: merging creates digest preserving weights.
	c2 := newRollupBucket(30)
	for i := 0; i < 10; i++ {
		c2.addPoint(100, ts+int64(i)*1000)
	}
	merged := newRollupBucket(30)
	merged.mergeStored(c1)
	if merged.digest != nil {
		t.Fatalf("merged single constant should still have nil digest")
	}
	merged.mergeStored(c2)
	if merged.digest == nil {
		t.Fatalf("merged differing constants should materialize digest")
	}
	if got := merged.digest.Count(); got != 20 {
		t.Fatalf("merged digest count = %v, want 20", got)
	}
	if p10, _ := merged.value(Pxx(10)); math.Abs(p10-42) > 1 {
		t.Fatalf("merged p10 = %v, want ~42", p10)
	}
	if p90, _ := merged.value(Pxx(90)); math.Abs(p90-100) > 1 {
		t.Fatalf("merged p90 = %v, want ~100", p90)
	}

	// Constant-to-varying transition on addPoint preserves prior constant weight.
	b := newRollupBucket(30)
	for i := 0; i < 9; i++ {
		b.addPoint(10, ts+int64(i)*1000)
	}
	if b.digest != nil {
		t.Fatalf("expected nil digest before first differing value")
	}
	b.addPoint(100, ts+9000)
	if b.digest == nil || b.digest.Count() != 10 {
		t.Fatalf("expected materialized digest with count 10, got %v", b.digest)
	}
	if p50, _ := b.value(AggP50); p50 > 20 {
		t.Fatalf("p50 after 9x10 + 1x100 = %v, expected near 10", p50)
	}

	// Clone respects includeDigest without mutating source.
	clonedNoDigest := b.clone(false)
	if clonedNoDigest.digest != nil || b.digest == nil {
		t.Fatalf("clone(false) invariant broken")
	}
	clonedWithDigest := b.clone(true)
	if clonedWithDigest.digest == nil || clonedWithDigest.digest == b.digest {
		t.Fatalf("clone(true) did not copy digest")
	}
}

func TestCoarseRollupImmutableAccumulatorAndIdempotency(t *testing.T) {
	ctx := context.Background()
	policy := RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 600 * time.Minute},
			{Interval: 5 * time.Minute, Retention: 3000 * time.Minute},
			{Interval: time.Hour, Retention: 600 * time.Hour},
			{Interval: 24 * time.Hour, Retention: 2400 * time.Hour},
		},
	}
	s := newRollupStore(t, policy)
	if err := s.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 30}); err != nil {
		t.Fatal(err)
	}

	hourStart := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	c5m := newRollupBucket(30)
	c5m.tagsHash, c5m.tagsJSON = emptyTagsHash, emptyTagsJSON
	c5m.labelsHash, c5m.labelsJSON = emptyTagsHash, emptyTagsJSON
	c5m.addPoint(10, hourStart.UnixMilli())
	c5m.addPoint(30, hourStart.Add(2*time.Minute).UnixMilli())

	childKey := rollupKey{entityID: "n1", tagsHash: emptyTagsHash, labelsHash: emptyTagsHash, bucket: hourStart.UnixMilli()}
	s.addCoarseChildren("cpu.usage", time.Hour, []time.Duration{24 * time.Hour}, map[rollupKey]*rollupBucket{childKey: c5m}, true, 5*time.Minute)
	// Second call with the same child timestamp must be idempotent.
	s.addCoarseChildren("cpu.usage", time.Hour, []time.Duration{24 * time.Hour}, map[rollupKey]*rollupBucket{childKey: c5m}, true, 5*time.Minute)

	parentKey := coarseRollupKey{
		metricName: "cpu.usage",
		interval:   time.Hour,
		rollupKey:  rollupKey{entityID: "n1", tagsHash: emptyTagsHash, labelsHash: emptyTagsHash, bucket: hourStart.UnixMilli()},
	}
	s.coarseMu.RLock()
	parent := s.coarse[parentKey]
	s.coarseMu.RUnlock()
	if parent == nil || parent.acc == nil || parent.children != nil {
		t.Fatalf("1h parent should use direct accumulator without children map: %+v", parent)
	}
	if parent.acc.count != 2 || parent.acc.sum != 40 {
		t.Fatalf("double addCoarseChildren broke idempotency: count=%d sum=%v", parent.acc.count, parent.acc.sum)
	}

	// Query via SeriesBatch reads directly from parent.acc.
	batch, err := s.SeriesBatch(ctx, BatchSeriesQuery{
		Specs: []BatchSeriesSpec{{MetricName: "cpu.usage", Aggregations: []Aggregation{AggAvg, AggP95}, Interval: time.Hour}},
		Start: hourStart,
		End:   hourStart.Add(time.Hour),
		Order: OrderAsc,
	}, hourStart.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	avgs := batch.Values["cpu.usage"][AggAvg]
	if len(avgs) != 1 || avgs[0].Value != 20 || avgs[0].Count != 2 {
		t.Fatalf("unexpected SeriesBatch from parent.acc: %#v", avgs)
	}

	// Tag-filtered delete removes matching direct accumulator.
	taggedParent := newRollupBucket(30)
	taggedParent.tagsHash, taggedParent.tagsJSON = "t1", `{"env":"prod"}`
	taggedParent.labelsHash, taggedParent.labelsJSON = emptyTagsHash, emptyTagsJSON
	taggedParent.addPoint(50, hourStart.UnixMilli())
	s.addCoarseChildren("cpu.usage", 24*time.Hour, nil, map[rollupKey]*rollupBucket{
		{entityID: "n2", tagsHash: "t1", labelsHash: emptyTagsHash, bucket: hourStart.UnixMilli()}: taggedParent,
	}, true, time.Hour)
	deleted, err := s.deleteCoarseRollupsMatching("cpu.usage", "", map[string]string{"env": "prod"})
	if err != nil || deleted != 1 {
		t.Fatalf("deleteCoarseRollupsMatching with tag = (%d, %v), want (1, nil)", deleted, err)
	}
}

func TestRawSeriesEmptyLabelZeroAllocPromoteAndDemote(t *testing.T) {
	ctx := context.Background()
	s := newMemStore(t)
	if err := s.CreateMetric(ctx, Definition{Name: "mem.used", Type: TypeGauge, RetentionDays: 1}); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Truncate(time.Millisecond)
	p1 := base.Add(-4 * time.Minute)
	p2 := base.Add(-30 * time.Second)
	p3 := base.Add(-10 * time.Second)

	// 1. Write empty-label points: no label slices or maps allocated.
	prepared, err := prepareMetricPoints([]Point{
		{MetricName: "mem.used", EntityID: "n1", Timestamp: p1, Value: 100},
		{MetricName: "mem.used", EntityID: "n1", Timestamp: p2, Value: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.writeRawPointsAt(prepared, base)

	key := rawSeriesKey{metricName: "mem.used", entityID: "n1", tagsHash: emptyTagsHash}
	s.rawMu.RLock()
	series := s.raw[key]
	if series == nil || series.labelIDs != nil || series.labelHashes != nil || series.labelsJSON != nil {
		s.rawMu.RUnlock()
		t.Fatalf("expected nil label metadata for empty-label series, got %+v", series)
	}
	s.rawMu.RUnlock()

	// 2. Write a non-empty labeled point: promotes empty labelID=0 cleanly while existing points keep {}.
	prepared2, err := prepareMetricPoints([]Point{
		{MetricName: "mem.used", EntityID: "n1", Timestamp: p3, Value: 300, Labels: map[string]string{"k": "v"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.writeRawPointsAt(prepared2, base)

	pts, err := s.Query(ctx, Query{MetricName: "mem.used", EntityID: "n1", Start: base.Add(-10 * time.Minute), End: base})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 3 || len(pts[0].Labels) != 0 || len(pts[1].Labels) != 0 || pts[2].Labels["k"] != "v" {
		t.Fatalf("promoted query points mismatch: %#v", pts)
	}

	// 3. Replace non-empty sample with empty-label sample -> compactRawLabels demotes back to nil metadata.
	prepared3, err := prepareMetricPoints([]Point{
		{MetricName: "mem.used", EntityID: "n1", Timestamp: p3, Value: 350},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.writeRawPointsAt(prepared3, base)

	s.rawMu.RLock()
	series = s.raw[key]
	if series.labelIDs != nil || series.labelHashes != nil || series.labelsJSON != nil {
		s.rawMu.RUnlock()
		t.Fatalf("expected demoted nil label metadata after replacing non-empty label, got %+v", series)
	}
	s.rawMu.RUnlock()
}
