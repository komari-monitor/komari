package public

// Successive startups of the same binary should reuse its extracted index.
import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheReuse(t *testing.T) {
	t.Chdir(t.TempDir())
	old := defaultDistCacheDir
	t.Cleanup(func() { defaultDistCacheDir = old })
	if err := PrepareDefaultDist(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(defaultDistCacheDir, IndexFile)
	at := time.Unix(1600000000, 0)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	if err := PrepareDefaultDist(); err != nil {
		t.Fatal(err)
	}
	s, err := os.Stat(path)
	if err != nil || !s.ModTime().Equal(at) {
		t.Fatalf("cache rewritten: %v %v", s, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := PrepareDefaultDist(); err != nil {
		t.Fatalf("repair incomplete cache: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
