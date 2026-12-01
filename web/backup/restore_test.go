package backup

// Verify that failed publication does not remove the destination or leave staged files.
import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFailedPublishKeepsDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	target := filepath.Join("data", "backup.zip")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	if _, err := w.Create("komari-backup-markup"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := SaveUploadedBackup(&buf, "backup.zip"); err == nil {
		t.Fatal("replaced destination directory")
	}
	s, err := os.Stat(target)
	if err != nil || !s.IsDir() {
		t.Fatalf("previous destination: %v", err)
	}
	files, err := os.ReadDir("data")
	if err != nil || len(files) != 1 {
		t.Fatalf("staged files: %v, %v", files, err)
	}
}
