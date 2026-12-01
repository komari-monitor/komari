package metricstore

// Guards the query-path sorts: fillMetricSeriesOwned keeps its hot path at one
// allocation and query.go stays free of reflection-based sort calls.
// Function index: L16 fillFixture / L32 TestQuerySortsAvoidReflectSort / L42 TestFillMetricSeriesOwnedSortAllocs / L55 BenchmarkFillMetricSeriesOwned

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"
)

// fillFixture builds a gap-free series of n points spaced 10s apart.
func fillFixture(n int) (MetricSeries, time.Time, time.Time) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	value := 1.0
	tags := map[string]string{"host": "node-1"}
	points := make([]MetricValue, 0, n)
	for i := range n {
		points = append(points, MetricValue{
			Time:  start.Add(time.Duration(i) * 10 * time.Second),
			Value: &value,
			Tags:  tags,
		})
	}
	series := MetricSeries{MetricName: "cpu", EntityID: "node-1", Interval: 10 * time.Second, Points: points}
	return series, start, points[len(points)-1].Time
}

func TestQuerySortsAvoidReflectSort(t *testing.T) {
	src, err := os.ReadFile("query.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(src, []byte("sort.")) {
		t.Fatal("query.go still uses reflection-based sort calls; use slices.Sort* instead")
	}
}

func TestFillMetricSeriesOwnedSortAllocs(t *testing.T) {
	series, start, end := fillFixture(1000)
	ctx := context.Background()
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := fillMetricSeriesOwned(ctx, series, start, end); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 1 {
		t.Fatalf("fillMetricSeriesOwned allocates %.0f times, want <= 1", allocs)
	}
}

func BenchmarkFillMetricSeriesOwned(b *testing.B) {
	series, start, end := fillFixture(1000)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := fillMetricSeriesOwned(ctx, series, start, end); err != nil {
			b.Fatal(err)
		}
	}
}
