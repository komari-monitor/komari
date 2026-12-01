package metric

// Function index: L12 TestStatsWorkspace

// TestStatsWorkspace covers percentile interpolation, input ownership and scratch allocations.
import (
	"math"
	"testing"
	"time"
)

func TestStatsWorkspace(t *testing.T) {
	points := make([]Point, 256)
	for i := range points {
		points[i] = Point{Timestamp: time.Unix(int64(i), 0), Value: float64(255 - i)}
	}
	got, err := CalculateStats(points)
	if err != nil || got.P50 != 127.5 || math.Abs(got.P95-242.25) > 1e-10 || math.Abs(got.P99-252.45) > 1e-10 || got.First != 255 || got.Last != 0 {
		t.Fatalf("stats %+v, %v", got, err)
	}
	for i, p := range points {
		if p.Value != float64(255-i) {
			t.Fatal("input changed")
		}
	}
	n := testing.AllocsPerRun(30, func() { _, _ = CalculateStats(points) })
	t.Logf("allocs/op %.0f", n)
	if n > 1 {
		t.Fatalf("want at most one value buffer, got %.0f", n)
	}
}
