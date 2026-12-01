package metricstore

// Function index: L13 chartCost L39 TestChartCost L70 BenchmarkChartCost

// chartCost exercises source ownership, independent nullable values and regular cadence.
import (
	"context"
	"github.com/komari-monitor/komari/pkg/metric"
	"testing"
	"time"
)

func chartCost(t testing.TB, raw bool, n int) func() {
	id := metric.NewSeriesIdentity("host", nil)
	rawPoints := make([]metric.Point, n)
	buckets := make([]metric.AggregatePoint, n)
	for i := range n {
		at := time.Unix(int64(i), 0)
		rawPoints[i] = metric.Point{Timestamp: at, Value: float64(i), EntityID: "host", SeriesIdentity: id}
		buckets[i] = metric.AggregatePoint{Bucket: at, Value: float64(i), Count: 1, EntityID: "host", SeriesIdentity: id}
	}
	result := MetricsResult{IsRaw: raw, Definitions: map[string]metric.Definition{"cpu": {}}, Raw: map[string][]metric.Point{"cpu": rawPoints}, Values: map[string]map[metric.Aggregation][]metric.AggregatePoint{"cpu": {metric.AggAvg: buckets}}}
	req := MetricsQuery{Specs: []MetricSpec{{Name: "cpu"}}, Order: metric.OrderAsc}
	return func() {
		out, err := buildQuerySeries(context.Background(), req, result)
		if err != nil || len(out) != 1 || len(out[0].Points) != n {
			t.Fatal(err)
		}
		points := out[0].Points
		if *points[0].Value != 0 || *points[n-1].Value != float64(n-1) {
			t.Fatal("point value")
		}
		*points[0].Value = 999
		if *points[1].Value != 1 || rawPoints[0].Value != 0 || buckets[0].Value != 0 {
			t.Fatal("shared sample")
		}
	}
}
func TestChartCost(t *testing.T) {
	for _, entry := range []struct {
		name string
		raw  bool
	}{{"R51Raw", true}, {"R52Rollup", false}} {
		t.Run(entry.name, func(t *testing.T) {
			for _, length := range []int{255, 257, 513} {
				chartCost(t, entry.raw, length)()
			}
			n := testing.AllocsPerRun(30, chartCost(t, entry.raw, 256))
			t.Logf("allocs/op %.0f", n)
			if n > 30 {
				t.Fatalf("want at most 30 allocations")
			}
		})
	}
	t.Run("R53Regular", func(t *testing.T) {
		s, start, end := fillFixture(256)
		s.Interval = 0
		n := testing.AllocsPerRun(30, func() {
			o, e := fillMetricSeriesOwned(context.Background(), s, start, end)
			if e != nil || o.Interval != 10*time.Second || len(o.Points) != 256 {
				t.Fatal(e, o.Interval)
			}
		})
		t.Logf("allocs/op %.0f", n)
		if n != 0 {
			t.Fatal("regular cadence scratch allocation")
		}
	})
}
func BenchmarkChartCost(b *testing.B) {
	for _, entry := range []struct {
		name string
		raw  bool
	}{{"R51Raw", true}, {"R52Rollup", false}} {
		b.Run(entry.name, func(b *testing.B) {
			run := chartCost(b, entry.raw, 256)
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
		})
	}
}
