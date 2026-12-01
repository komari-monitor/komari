package metricstore

// TestMetricSnapshotIncludesCommittedWAL keeps the writer open while opening the exported database.
import (
	"context"
	"database/sql"
	"github.com/komari-monitor/komari/pkg/metric"
	"path/filepath"
	"testing"
)

func TestMetricSnapshotIncludesCommittedWAL(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := metric.Open(ctx, metric.SQLite(filepath.Join(dir, "custom.db")))
	if err != nil {
		t.Fatal(err)
	}
	storeMu.Lock()
	old := store
	store = s
	storeMu.Unlock()
	t.Cleanup(func() { storeMu.Lock(); store = old; storeMu.Unlock(); s.Close() })
	for _, q := range []string{"PRAGMA wal_autocheckpoint=0", "CREATE TABLE snapshot_sample (value INTEGER)", "PRAGMA wal_checkpoint(TRUNCATE)", "INSERT INTO snapshot_sample VALUES (17)"} {
		if _, err = s.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(dir, "backup.db")
	if err := SnapshotSQLite(ctx, dest); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dest)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value int
	if err = db.QueryRow("SELECT value FROM snapshot_sample").Scan(&value); err != nil || value != 17 {
		t.Fatalf("snapshot: %d, %v", value, err)
	}
}
