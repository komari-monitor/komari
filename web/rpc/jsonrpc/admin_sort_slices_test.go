package jsonrpc

// Function index: L13 TestAdminSortsAvoidReflectSort.

import (
	"bytes"
	"os"
	"testing"
)

// The admin ordering paths sort small values ([]string, 16-24 byte structs);
// slices.Sort / slices.SortFunc avoid the reflection swapper and its allocs.
func TestAdminSortsAvoidReflectSort(t *testing.T) {
	for _, f := range []string{"admin.misc.go", "admin.ping.go", "admin.dbquery.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		for _, bad := range []string{"sort.Strings(", "sort.Slice("} {
			if bytes.Contains(src, []byte(bad)) {
				t.Errorf("%s still uses %s; use slices.Sort / slices.SortFunc", f, bad)
			}
		}
		if !bytes.Contains(src, []byte("slices.Sort")) {
			t.Errorf("%s does not use slices.Sort", f)
		}
	}
}
