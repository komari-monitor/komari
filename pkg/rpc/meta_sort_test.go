package rpc

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Function index: L12 TestSortsAvoidReflectSort.

func TestSortsAvoidReflectSort(t *testing.T) {
	src, err := os.ReadFile("meta.go")
	if err != nil {
		t.Fatal(err)
	}
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	text := string(src)
	if strings.Contains(text, "sort.Slice(") {
		t.Fatal("meta.go still uses reflection-based sort calls; use slices.SortFunc")
	}
	if !strings.Contains(text, "slices.Sort") {
		t.Fatal("meta.go does not use slices.Sort")
	}
}
