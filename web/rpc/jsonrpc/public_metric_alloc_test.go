package jsonrpc

// Function index: L16 TestTagKeyWorkspace L28 TestPingExtremaWorkspace L64 TestLatestWorkspace
// L86 TestFilteredPingWorkspace

// TestTagKeyWorkspace checks the wire key. TestPingExtremaWorkspace and TestLatestWorkspace cover scalar result ownership.
// TestFilteredPingWorkspace covers a single requested task among hundreds of groups.
import (
	"github.com/komari-monitor/komari/pkg/metric"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTagKeyWorkspace(t *testing.T) {
	v := strings.Repeat("x", 80)
	tags := map[string]string{"b": v, "a": v, "c": v}
	if got := publicMetricTagsKey(tags); got != "a="+v+"\x00b="+v+"\x00c="+v+"\x00" {
		t.Fatal(got)
	}
	n := testing.AllocsPerRun(30, func() { _ = publicMetricTagsKey(tags) })
	t.Logf("allocs/op %.0f", n)
	if n > 2 {
		t.Fatalf("want at most two buffers, got %.0f", n)
	}
}
func TestPingExtremaWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func([]metric.AggregatePoint) *float64
		want float64
	}{{"min", positiveAggregateMin, 1}, {"max", positiveAggregateMax, 128}} {
		t.Run(tc.name, func(t *testing.T) {
			p := make([]metric.AggregatePoint, 130)
			for i := range 128 {
				v := i + 1
				if tc.name == "min" {
					v = 128 - i
				}
				p[i] = metric.AggregatePoint{Value: float64(v), Count: 1}
			}
			p[128].Value = 1000
			p[129] = metric.AggregatePoint{Value: -10, Count: 1}
			if tc.fn(nil) != nil {
				t.Fatal("empty")
			}
			got := tc.fn(p)
			if got == nil || *got != tc.want {
				t.Fatal(got)
			}
			*got = 777
			if p[127].Value != tc.want {
				t.Fatal("aliased input")
			}
			n := testing.AllocsPerRun(30, func() { _ = tc.fn(p) })
			t.Logf("allocs/op %.0f", n)
			if n > 1 {
				t.Fatalf("want one result, got %.0f", n)
			}
		})
	}
}
func TestLatestWorkspace(t *testing.T) {
	p := make([]metric.AggregatePoint, 130)
	for i := range 128 {
		p[i] = metric.AggregatePoint{Bucket: time.Unix(int64(i), 0), Value: float64(i), Count: 1}
	}
	p[128] = p[127]
	p[128].Value = 888
	p[129] = metric.AggregatePoint{Bucket: time.Unix(130, 0), Value: -1, Count: 1}
	got := latestPositiveAggregate(p)
	if got == nil || *got != 127 || latestPositiveAggregate(nil) != nil {
		t.Fatal(got)
	}
	*got = 777
	if p[127].Value != 127 {
		t.Fatal("aliased input")
	}
	n := testing.AllocsPerRun(30, func() { _ = latestPositiveAggregate(p) })
	t.Logf("allocs/op %.0f", n)
	if n > 1 {
		t.Fatalf("want one result, got %.0f", n)
	}
}
func TestFilteredPingWorkspace(t *testing.T) {
	groups := publicPingMetricAggregateGroups{Avg: make(map[string][]metric.AggregatePoint)}
	for i := range 512 {
		groups.Avg[strconv.Itoa(i)] = []metric.AggregatePoint{{Value: 12, Count: 1}}
	}
	filter := map[string]bool{"51": true, "missing": true, "52": false}
	run := func() []publicPingMetricTaskStats {
		return publicPingStatsFromAggregateGroups("e", groups, nil, filter)
	}
	got := run()
	if len(got) != 1 || got[0].TaskID != "51" || got[0].Total != 1 {
		t.Fatal(got)
	}
	n := testing.AllocsPerRun(30, func() { _ = run() })
	t.Logf("allocs/op %.0f", n)
	if n > 15 {
		t.Fatalf("filtered workspace grew with unrelated tasks: %.0f", n)
	}
}
