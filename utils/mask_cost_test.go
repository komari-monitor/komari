package utils

// Function index: L13 maskCosts L28 TestMaskCost L46 BenchmarkMaskCost

// maskCosts pins Unicode output and measures four distinct masking workloads.
import (
	"strings"
	"testing"
)

var maskCostSink string

func maskCosts() []struct {
	name, input, word, want string
	limit                   int
} {
	text := strings.Repeat("白", 128)
	return []struct {
		name, input, word, want string
		limit                   int
	}{
		{"R55BlankTerms", text, " \t", text, 0},
		{"R56FuzzyWindow", text + "一二三四五六", "一二三四五七", text + "一********六", 8},
		{"R57ShortWord", text + "月光", "月光", text + "********", 8},
		{"R58NoMatch", text, "一二三四五六七八九十", text, 5},
	}
}
func TestMaskCost(t *testing.T) {
	for _, c := range maskCosts() {
		t.Run(c.name, func(t *testing.T) {
			words := []string{c.word}
			n := testing.AllocsPerRun(15, func() { maskCostSink = DataMasking(c.input, words) })
			if maskCostSink != c.want {
				t.Fatalf("got %q, want %q", maskCostSink, c.want)
			}
			t.Logf("allocs/op %.0f", n)
			if n > float64(c.limit) {
				t.Fatalf("want <=%d allocations", c.limit)
			}
		})
	}
	if got := DataMasking("\xff", []string{" "}); got != "�" {
		t.Fatalf("invalid UTF-8: %q", got)
	}
}
func BenchmarkMaskCost(b *testing.B) {
	for _, c := range maskCosts() {
		b.Run(c.name, func(b *testing.B) {
			words := []string{c.word}
			b.ReportAllocs()
			for b.Loop() {
				maskCostSink = DataMasking(c.input, words)
			}
		})
	}
}
