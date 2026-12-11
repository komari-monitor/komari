package metric

import (
	"fmt"
	"runtime"
	"testing"
	"time"
)

func buildBenchCoarseStore() *Store {
	s := &Store{
		coarse:          make(map[coarseRollupKey]*coarseRollup),
		coarseNextClose: 0,
	}
	policy := DefaultConfig(DriverSQLite, ":memory:").RollupPolicy
	s.policy.Store(&policy)
	return s
}

func populateCoarseRollup24h(s *Store) {
	baseHour := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	baseDay := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	// Build 64 entities * 10 metrics feeding 12 5m children into 1h, and 24 1h children into 24h.
	for e := 0; e < 64; e++ {
		entity := fmt.Sprintf("node-%03d", e)
		for m := 0; m < 10; m++ {
			metricName := fmt.Sprintf("metric.%02d", m)
			children5m := make(map[rollupKey]*rollupBucket, 12)
			for i := 0; i < 12; i++ {
				b := newRollupBucket(30)
				ts := baseHour + int64(i)*5*60*1000
				for p := 0; p < 5; p++ {
					val := float64((e+m+i+p)%25) + 0.5
					if m%2 == 0 {
						val = 0 // half constant metrics, half varying
					}
					b.addPoint(val, ts+int64(p)*10000)
				}
				children5m[rollupKey{
					entityID: entity, tagsHash: emptyTagsHash, labelsHash: emptyTagsHash, bucket: ts,
				}] = b
			}
			s.addCoarseChildren(metricName, time.Hour, []time.Duration{24 * time.Hour}, children5m, true, 5*time.Minute)

			children1h := make(map[rollupKey]*rollupBucket, 24)
			for h := 0; h < 24; h++ {
				b := newRollupBucket(30)
				ts := baseDay + int64(h)*3600*1000
				for p := 0; p < 12; p++ {
					val := float64((e+m+h+p)%25) + 0.5
					if m%2 == 0 {
						val = 0
					}
					b.addPoint(val, ts+int64(p)*60000)
				}
				children1h[rollupKey{
					entityID: entity, tagsHash: emptyTagsHash, labelsHash: emptyTagsHash, bucket: ts,
				}] = b
			}
			s.addCoarseChildren(metricName, 24*time.Hour, nil, children1h, true, time.Hour)
		}
	}
}

func measureLiveHeapBytes(build func() any) float64 {
	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	holder := build()
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(holder)
	if after.HeapAlloc <= before.HeapAlloc {
		return 0
	}
	return float64(after.HeapAlloc - before.HeapAlloc)
}

func BenchmarkCoarseRollup24hMemory(b *testing.B) {
	live := measureLiveHeapBytes(func() any {
		s := buildBenchCoarseStore()
		populateCoarseRollup24h(s)
		return s
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := buildBenchCoarseStore()
		populateCoarseRollup24h(s)
	}
	b.ReportMetric(live, "live-B/op")
}

func BenchmarkScanCoarseRollup24h(b *testing.B) {
	s := buildBenchCoarseStore()
	populateCoarseRollup24h(s)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	query := BatchSeriesQuery{
		Specs:    []BatchSeriesSpec{{MetricName: "metric.01", Aggregations: []Aggregation{AggAvg, AggP95}, Interval: 24 * time.Hour}},
		Start:    start,
		End:      end,
		OmitTags: true,
	}
	group := &batchSeriesGroup{
		key:         batchSeriesGroupKey{resolution: 24 * time.Hour, needDigest: true},
		metricNames: map[string]struct{}{"metric.01": {}},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var arena queryStateArena
		acc := map[string]*metricSeriesAccumulator{
			"metric.01": {
				spec:        query.Specs[0],
				compression: 30,
				needDigest:  true,
				needSummary: true,
				groups:      make(map[rollupKey]*rollupAggregateState),
				states:      &arena,
			},
		}
		seriesByIdentity := make(map[seriesIdentity]*seriesReadMeta, 64)
		if err := s.scanCoarseRollupGroup(query, group, seriesByIdentity, acc); err != nil {
			b.Fatal(err)
		}
		arena.release()
	}
}

func BenchmarkConstantMetricRollup(b *testing.B) {
	tsBase := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	live := measureLiveHeapBytes(func() any {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(0, tsBase+int64(p)*1000)
			}
			clones[j] = rb.clone(true)
		}
		return clones
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(0, tsBase+int64(p)*1000)
			}
			clones[j] = rb.clone(true)
		}
	}
	b.ReportMetric(live, "live-B/op")
}

func BenchmarkVaryingMetricRollupClone(b *testing.B) {
	tsBase := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	live := measureLiveHeapBytes(func() any {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(float64(p%20)+0.5, tsBase+int64(p)*1000)
			}
			clones[j] = rb.clone(true)
		}
		return clones
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(float64(p%20)+0.5, tsBase+int64(p)*1000)
			}
			clones[j] = rb.clone(true)
		}
	}
	b.ReportMetric(live, "live-B/op")
}

func BenchmarkVaryingMetricRollupCompactAndClone(b *testing.B) {
	tsBase := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	live := measureLiveHeapBytes(func() any {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(float64(p%20)+0.5, tsBase+int64(p)*1000)
			}
			rb.compactDigest()
			clones[j] = rb.clone(true)
		}
		return clones
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clones := make([]*rollupBucket, 64)
		for j := 0; j < 64; j++ {
			rb := newRollupBucket(30)
			for p := 0; p < 60; p++ {
				rb.addPoint(float64(p%20)+0.5, tsBase+int64(p)*1000)
			}
			rb.compactDigest()
			clones[j] = rb.clone(true)
		}
	}
	b.ReportMetric(live, "live-B/op")
}

func makeEmptyLabelPoints(ts time.Time) []preparedMetricPoint {
	tsMilli := ts.UnixMilli()
	pts := make([]preparedMetricPoint, 0, 64*20)
	for e := 0; e < 64; e++ {
		entity := fmt.Sprintf("node-%03d", e)
		for m := 0; m < 20; m++ {
			pts = append(pts, preparedMetricPoint{
				metricName: fmt.Sprintf("metric.%02d", m),
				entityID:   entity,
				tagsHash:   emptyTagsHash,
				tagsJSON:   emptyTagsJSON,
				labelsHash: emptyTagsHash,
				labelsJSON: emptyTagsJSON,
				timestamp:  tsMilli,
				value:      float64(e + m),
			})
		}
	}
	return pts
}

func BenchmarkRawSeriesWriteEmptyLabelsCreate(b *testing.B) {
	now := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	pts := makeEmptyLabelPoints(now)

	live := measureLiveHeapBytes(func() any {
		s := &Store{raw: make(map[rawSeriesKey]*rawSeries)}
		s.writeRawPointsAt(pts, now)
		return s
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := &Store{raw: make(map[rawSeriesKey]*rawSeries)}
		s.writeRawPointsAt(pts, now)
	}
	b.ReportMetric(live, "live-B/op")
}

func BenchmarkRawSeriesWriteEmptyLabelsSteady(b *testing.B) {
	now := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	s := &Store{raw: make(map[rawSeriesKey]*rawSeries)}
	s.writeRawPointsAt(makeEmptyLabelPoints(now), now)
	pts := makeEmptyLabelPoints(now.Add(time.Second))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts := now.Add(time.Duration(i%30+2) * time.Second)
		tsMilli := ts.UnixMilli()
		for j := range pts {
			pts[j].timestamp = tsMilli
		}
		s.writeRawPointsAt(pts, ts)
	}
}
