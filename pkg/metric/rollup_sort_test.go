package metric

// Function index: L12 TestRemainingSorts

// TestRemainingSorts checks the scalar and group ordering paths.
import (
	"bytes"
	"os"
	"testing"
)

func TestRemainingSorts(t *testing.T) {
	for _, file := range []string{"coarse_rollup.go", "raw_points.go", "rollup_import.go", "restructure.go"} {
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
