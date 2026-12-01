package jsonrpc

// Function index: L12 TestRemainingSorts L27 TestMetricGroupOrdering

// TestRemainingSorts checks the scalar and group ordering paths.
import (
	"bytes"
	"os"
	"testing"
)

func TestRemainingSorts(t *testing.T) {
	for _, file := range []string{"public.metric.go", "common.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		for _, old := range []string{"sort.Strings(", "sort.Ints(", "sort.Float64s(", "sort.SliceStable(", "sort.Slice(intervals,"} {
			if bytes.Contains(src, []byte(old)) {
				t.Errorf("%s still uses %s", file, old)
			}
		}
	}
}

func TestMetricGroupOrdering(t *testing.T) {
	base := publicMetricSeries{Points: []publicMetricPoint{
		{entityID: "a\x00b"}, {entityID: "a", Tags: map[string]string{"z": "2"}, Count: 1},
		{entityID: "a", Tags: map[string]string{"a": "1"}}, {entityID: "a", Tags: map[string]string{"z": "2"}, Count: 3},
	}}
	got := splitPublicMetricSeries(base)
	if len(got) != 3 || got[0].EntityID != "a" || got[0].Tags["a"] != "1" || got[1].Tags["z"] != "2" || got[2].EntityID != "a\x00b" || len(got[1].Points) != 2 || got[1].Points[0].Count != 1 || got[1].Points[1].Count != 3 {
		t.Fatalf("unexpected group order: %+v", got)
	}
}
