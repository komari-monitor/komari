package metric

// Guards the slice-based sorts in the metric store: the files that used to sort
// through sort.Slice keep using slices.Sort*, and the helpers stay allocation
// free on their hot paths.
// Function index: L17 TestSortsAvoidReflectSort / L33 aggregateKeyFixture / L44 pointFixture / L53 TestSortHelpersAllocs / L64 BenchmarkSortAggregateGroupKeys / L74 BenchmarkSortedPointsUnordered.

import (
	"bytes"
	"os"
	"testing"
	"time"
)

var benchSortSink int

func TestSortsAvoidReflectSort(t *testing.T) {
	for _, name := range []string{"aggregate.go", "store.go", "hot_rollup.go"} {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		for _, call := range [][]byte{[]byte("sort.Slice("), []byte("sort.SliceStable("), []byte("sort.Strings("), []byte("sort.Ints(")} {
			if !bytes.Contains(src, call) {
				continue
			}
			t.Fatalf("%s still uses reflection-based sort calls; use slices.Sort* instead", name)
		}
	}
}

func aggregateKeyFixture(n int) []aggregateGroupKey {
	keys := make([]aggregateGroupKey, n)
	for i := range keys {
		keys[i] = aggregateGroupKey{
			aggregateSeriesKey: aggregateSeriesKey{metricName: "cpu", entityID: "node-1"},
			bucket:             int64((i*7919 + 13) % n),
		}
	}
	return keys
}

func pointFixture(n int) []Point {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	points := make([]Point, n)
	for i := range points {
		points[i] = Point{MetricName: "cpu", EntityID: "node-1", Timestamp: start.Add(time.Duration((i*7919+13)%n) * time.Second), Value: float64(i)}
	}
	return points
}

func TestSortHelpersAllocs(t *testing.T) {
	keys := aggregateKeyFixture(256)
	if allocs := testing.AllocsPerRun(100, func() { sortAggregateGroupKeys(keys) }); allocs > 0 {
		t.Fatalf("sortAggregateGroupKeys allocates %.0f times, want 0", allocs)
	}
	points := pointFixture(1000)
	if allocs := testing.AllocsPerRun(100, func() { sortedPoints(points) }); allocs > 1 {
		t.Fatalf("sortedPoints allocates %.0f times, want <= 1", allocs)
	}
}

func BenchmarkSortAggregateGroupKeys(b *testing.B) {
	src := aggregateKeyFixture(256)
	keys := make([]aggregateGroupKey, len(src))
	b.ReportAllocs()
	for b.Loop() {
		copy(keys, src)
		sortAggregateGroupKeys(keys)
	}
}

func BenchmarkSortedPointsUnordered(b *testing.B) {
	src := pointFixture(1000)
	b.ReportAllocs()
	for b.Loop() {
		benchSortSink = len(sortedPoints(src))
	}
}
