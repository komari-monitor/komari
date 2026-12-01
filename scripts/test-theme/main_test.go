package main

// Running test setup repeatedly must preserve a developer's frontend build.
import (
	"os"
	"path/filepath"
	"testing"
)

func TestFixturePreservesExistingAssets(t *testing.T) {
	dir := t.TempDir()
	if err := prepare(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dist.tar.zst", "komari-theme.json"} {
		path := filepath.Join(dir, name)
		if s, err := os.Stat(path); err != nil || s.Size() == 0 {
			t.Fatalf("missing %s", name)
		}
		if err := os.WriteFile(path, []byte("existing build"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepare(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dist.tar.zst", "komari-theme.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(b) != "existing build" {
			t.Fatalf("overwrote %s", name)
		}
	}
}
