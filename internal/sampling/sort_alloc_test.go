package sampling

// Allocation and stability guards for the remainder sort behind
// AllocateTargets. L15 TestSortRemaindersStable / L33 TestSortRemaindersAllocs
// / L46 BenchmarkAllocateTargets / L57 BenchmarkSortRemainders.

import (
	"reflect"
	"sort"
	"testing"
)

var benchTargets map[int]int

func TestSortRemaindersStable(t *testing.T) {
	src := []remainder{{0, .5}, {1, .2}, {2, .5}, {3, .9}, {4, .2}}
	for _, asc := range []bool{true, false} {
		got := append([]remainder(nil), src...)
		want := append([]remainder(nil), src...)
		sortRemainders(got, asc)
		sort.SliceStable(want, func(i, j int) bool {
			if asc {
				return want[i].frac < want[j].frac
			}
			return want[i].frac > want[j].frac
		})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("asc=%v: got %v, want %v", asc, got, want)
		}
	}
}

func TestSortRemaindersAllocs(t *testing.T) {
	r := make([]remainder, 16)
	for i := range r {
		r[i] = remainder{idx: i, frac: float64(i%3) / 3}
	}
	for _, asc := range []bool{true, false} {
		allocs := testing.AllocsPerRun(200, func() { sortRemainders(r, asc) })
		if allocs != 0 {
			t.Fatalf("sortRemainders(asc=%v) allocates %.0f times, want 0", asc, allocs)
		}
	}
}

func BenchmarkAllocateTargets(b *testing.B) {
	groups := make([]Group[int], 10)
	for i := range groups {
		groups[i] = Group[int]{Key: i, Length: 100 + i*7}
	}
	b.ReportAllocs()
	for b.Loop() {
		benchTargets = AllocateTargets(groups, 333)
	}
}

func BenchmarkSortRemainders(b *testing.B) {
	r := make([]remainder, 16)
	for i := range r {
		r[i] = remainder{idx: i, frac: float64(i%3) / 3}
	}
	b.ReportAllocs()
	for b.Loop() {
		sortRemainders(r, true)
	}
}
