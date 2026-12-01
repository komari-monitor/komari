package tasks

// Function index: L18 TestPingOrderSortAvoidsReflectSort / L33 TestPingOrderSortAllocs / L42 pingOrderIDs
//   L51 BenchmarkPingOrderSort

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

var benchPingOrderSink uint

// TestPingOrderSortAvoidsReflectSort guards UpdatePingTaskOrder against regressing to
// reflection-based sort.Slice; the ids slice is plain []uint and must use slices.Sort.
func TestPingOrderSortAvoidsReflectSort(t *testing.T) {
	src, err := os.ReadFile("ping.go")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	if strings.Contains(text, "sort.Slice(") {
		t.Fatal("ping.go still uses reflection-based sort calls; use slices.Sort")
	}
	if !strings.Contains(text, "slices.Sort(ids)") {
		t.Fatal("ping.go must sort task ids with slices.Sort(ids)")
	}
}

// TestPingOrderSortAllocs pins the task id sort to zero allocations.
func TestPingOrderSortAllocs(t *testing.T) {
	ids := pingOrderIDs(256)
	slices.Sort(ids)
	if a := testing.AllocsPerRun(100, func() { slices.Sort(ids); benchPingOrderSink = ids[0] }); a != 0 {
		t.Fatalf("slices.Sort allocated %v times, want 0", a)
	}
}

// pingOrderIDs returns n distinct task ids in a scrambled order.
func pingOrderIDs(n int) []uint {
	ids := make([]uint, n)
	for i := range ids {
		ids[i] = uint((i*7919 + 13) % 100003)
	}
	return ids
}

// BenchmarkPingOrderSort measures the id sort inside UpdatePingTaskOrder.
func BenchmarkPingOrderSort(b *testing.B) {
	for _, n := range []int{32, 512} {
		fixture := pingOrderIDs(n)
		ids := make([]uint, n)
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				copy(ids, fixture)
				slices.Sort(ids)
				benchPingOrderSink = ids[0]
			}
		})
	}
}
