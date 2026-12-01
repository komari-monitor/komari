package utils

// Function index: L13 TestRandomWorkspace L26 BenchmarkRandomWorkspace

// TestRandomWorkspace checks the output alphabet and allocation budget for large outputs.
import (
	"strings"
	"testing"
)

var randomWorkspaceSink string

func TestRandomWorkspace(t *testing.T) {
	for _, n := range []int{0, 1, 22, 8192} {
		v := GenerateRandomString(n)
		if len(v) != n || strings.Trim(v, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") != "" {
			t.Fatalf("invalid output of length %d", n)
		}
	}
	n := testing.AllocsPerRun(30, func() { randomWorkspaceSink = GenerateRandomString(8192) })
	t.Logf("allocs/op %.0f", n)
	if n > 2 {
		t.Fatalf("want at most two buffers, got %.0f", n)
	}
}
func BenchmarkRandomWorkspace(b *testing.B) {
	for _, tc := range []struct {
		name string
		n    int
	}{{"token", 22}, {"large", 8192}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				randomWorkspaceSink = GenerateRandomString(tc.n)
			}
		})
	}
}
