package jsonrpc

// Function index: L14 publicQueryCosts L50 TestPublicQueryCost L61 BenchmarkPublicQueryCost

// publicQueryCosts covers single-tag keys, normalized algorithms and sparse task selection.
import (
	"github.com/komari-monitor/komari/pkg/metric"
	"strconv"
	"testing"
)

var queryCostString string

func publicQueryCosts(t testing.TB) []struct {
	name  string
	limit int
	run   func()
} {
	tags := map[string]string{"a\x00b": "=台"}
	groups := publicPingMetricAggregateGroups{Avg: map[string][]metric.AggregatePoint{}}
	for i := range 1024 {
		groups.Avg[strconv.Itoa(i)] = []metric.AggregatePoint{{Count: 1, Value: 12}}
	}
	filter := map[string]bool{"234": true, "9999": true, "40": false}
	return []struct {
		name  string
		limit int
		run   func()
	}{
		{"R49SingleTag", 1, func() {
			queryCostString = publicMetricTagsKey(tags)
			if queryCostString != "a\x00b==台\x00" {
				t.Fatal(queryCostString)
			}
		}},
		{"R50Normalize", 1, func() {
			queryCostString = normalizeMetricAggregation("  P99.9  ")
			if queryCostString != "p99.9" {
				t.Fatal(queryCostString)
			}
		}},
		{"R54TaskFilter", 10, func() {
			got := publicPingStatsFromAggregateGroups("e", groups, nil, filter)
			if len(got) != 1 || got[0].TaskID != "234" {
				t.Fatal(got)
			}
		}},
	}
}
func TestPublicQueryCost(t *testing.T) {
	for _, c := range publicQueryCosts(t) {
		t.Run(c.name, func(t *testing.T) {
			n := testing.AllocsPerRun(30, c.run)
			t.Logf("allocs/op %.0f", n)
			if n > float64(c.limit) {
				t.Fatalf("want <=%d allocations", c.limit)
			}
		})
	}
}
func BenchmarkPublicQueryCost(b *testing.B) {
	for _, c := range publicQueryCosts(b) {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c.run()
			}
		})
	}
}
