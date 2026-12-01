//go:build komari_audit

package repro

// The two subprocesses exercise the same singleton startup and restore paths as separate server boots.
import (
	"bytes"
	"context"
	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/web/api/admin"
	"github.com/komari-monitor/komari/web/backup"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalBackupRoundTrip(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"export", "restore"} {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestBackupBoot$")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "KOMARI_AUDIT_BOOT="+phase, "KOMARI_AUDIT_DIR="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", phase, err, out)
		}
	}
}

func TestBackupBoot(t *testing.T) {
	phase := os.Getenv("KOMARI_AUDIT_BOOT")
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if phase == "" || dir != os.Getenv("KOMARI_AUDIT_DIR") {
		t.Skip("subprocess helper")
	}
	if err := os.MkdirAll("data", 0700); err != nil {
		t.Fatal(err)
	}
	flags.DatabaseFile = "./data/komari.db"
	if err := dbcore.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbcore.Close() })
	if phase == "export" {
		if err := config.Set(metricstore.MetricDBDSNKey, filepath.Join(dir, "custom.db")); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := metricstore.InitializeStore(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metricstore.CloseStoreContext(ctx) })
	if phase == "restore" {
		rows, _, release, err := metricstore.QueryContext(ctx, "SELECT value FROM audit_sample")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		defer rows.Close()
		var value int
		if !rows.Next() || rows.Scan(&value) != nil || value != 12 {
			t.Fatalf("restored value %d, want 12", value)
		}
		return
	}
	for _, q := range []string{"PRAGMA wal_autocheckpoint=0", "CREATE TABLE audit_sample(value INTEGER)", "PRAGMA wal_checkpoint(TRUNCATE)", "INSERT INTO audit_sample VALUES(12)"} {
		if _, _, err := metricstore.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/download/backup", nil)
	admin.DownloadBackup(c)
	if w.Code != 200 {
		t.Fatalf("download (%d): %s", w.Code, w.Body.String())
	}
	archives, err := filepath.Glob("data/backup/backup-*.zip")
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives %v: %v", archives, err)
	}
	archived, err := os.ReadFile(archives[0])
	if err != nil || !bytes.Equal(archived, w.Body.Bytes()) {
		t.Fatal("download differs from archived ZIP")
	}
	if err := backup.SaveUploadedBackup(w.Body, "backup.zip"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := metricstore.ExecContext(ctx, "UPDATE audit_sample SET value=99"); err != nil {
		t.Fatal(err)
	}
}
