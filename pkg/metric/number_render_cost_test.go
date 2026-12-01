package metric

// Function index: L13 TestNumberRenderCost

// TestNumberRenderCost covers custom percentile text and millisecond rounding.
import (
	"math"
	"strconv"
	"testing"
	"time"
)

func TestNumberRenderCost(t *testing.T) {
	t.Run("R86PercentileName", func(t *testing.T) {
		n := testing.AllocsPerRun(50, func() { costText = string(Pxx(99.75)) })
		t.Logf("allocs/op %.0f", n)
		if n > 1 || costText != "p99.75" {
			t.Fatal(n, costText)
		}
		n = testing.AllocsPerRun(50, func() { costText = string(Pxx(90)) })
		t.Logf("p90 allocs/op %.0f", n)
		if n != 0 || costText != "p90" {
			t.Fatal(n, costText)
		}
		for _, p := range []float64{math.SmallestNonzeroFloat64, math.MaxFloat64, math.NaN(), math.Inf(1)} {
			if got := Pxx(p); string(got) != "p"+strconv.FormatFloat(p, 'f', -1, 64) {
				t.Fatal(got)
			}
		}
	})
	t.Run("R87PercentileFraction", func(t *testing.T) {
		n := testing.AllocsPerRun(50, func() { costText, _ = percentileFractionString("p99.75") })
		t.Logf("allocs/op %.0f", n)
		if n > 1 || costText != "0.9975" {
			t.Fatal(n, costText)
		}
		if _, ok := percentileFractionString("pNaN"); ok {
			t.Fatal("non-finite SQL percentile")
		}
	})
	t.Run("R88TimeoutCeil", func(t *testing.T) {
		for _, d := range []time.Duration{-1, 0, 1, time.Millisecond, time.Millisecond + 1, math.MaxInt64} {
			want := d.Milliseconds()
			if d > 0 && d%time.Millisecond != 0 {
				want++
			}
			want = min(int64(math.MaxInt), max(int64(0), want))
			if got := durationMillis(d); int64(got) != want {
				t.Fatalf("ceil(%v)=%d want %d", d, got, want)
			}
		}
	})
}
