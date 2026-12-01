package auditlog

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Function index: L12 TestSortsAvoidReflectSort.

func TestSortsAvoidReflectSort(t *testing.T) {
	src, err := os.ReadFile("format.go")
	if err != nil {
		t.Fatal(err)
	}
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	text := string(src)
	if strings.Contains(text, "sort.Strings(") || strings.Contains(text, "sort.Slice(") {
		t.Fatal("format.go still uses reflection-based sort calls; use slices.Sort")
	}
	if !strings.Contains(text, "slices.Sort(") {
		t.Fatal("format.go does not use slices.Sort")
	}
}
