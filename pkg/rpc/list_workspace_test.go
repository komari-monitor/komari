package rpc

// Function index: L12 TestMethodListWorkspace

// TestMethodListWorkspace checks ordering, visibility and snapshot ownership for both views.
import (
	"slices"
	"strings"
	"testing"
)

func TestMethodListWorkspace(t *testing.T) {
	for _, internal := range []bool{false, true} {
		want := ListMethods()
		want = slices.DeleteFunc(want, func(s string) bool { return !internal && strings.HasPrefix(s, "rpc.") })
		slices.Sort(want)
		got := listMethods(internal)
		if !slices.Equal(got, want) {
			t.Fatal(got, want)
		}
		if len(got) > 0 {
			got[0] = "mutated"
		}
		if !slices.Equal(listMethods(internal), want) {
			t.Fatal("snapshot alias")
		}
		n := testing.AllocsPerRun(30, func() { _ = listMethods(internal) })
		t.Logf("internal=%v allocs/op %.0f", internal, n)
		if n > 1 {
			t.Errorf("want at most one snapshot, got %.0f", n)
		}
	}
}
