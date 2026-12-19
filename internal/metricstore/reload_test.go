package metricstore

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/komari-monitor/komari/internal/config"
)

func TestReloadRetentionPolicyUpdatesStoreInPlace(t *testing.T) {
	// Cleanup runs in reverse order. Close the active SQLite store before
	// removing its directory, otherwise Windows cannot remove metrics2.db.
	dir := t.TempDir()
	prepareRecoveryTest(t)
	dbPath := filepath.Join(dir, "metrics.db")
	if err := config.SetMany(map[string]any{
		MetricDBDriverKey:                 "sqlite",
		MetricDBDSNKey:                    dbPath,
		MetricRollupHourRetentionHoursKey: 600,
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	if err := InitializeStore(); err != nil {
		t.Fatalf("InitializeStore failed: %v", err)
	}
	before := GetStore()
	if before == nil {
		t.Fatal("expected initialized store")
	}

	// Changing only rollup retention must update the active Store in-place
	// without closing connections or discarding unsealed in-memory coarse rollups.
	if err := config.SetMany(map[string]any{
		MetricRollupHourRetentionHoursKey: 720,
	}); err != nil {
		t.Fatalf("update retention config: %v", err)
	}
	if err := Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	after := GetStore()
	if after != before {
		t.Fatalf("expected in-place policy update to preserve Store instance, got new pointer %p != %p", after, before)
	}

	// Changing DSN must replace the Store with a new instance.
	dbPath2 := filepath.Join(dir, "metrics2.db")
	if err := config.SetMany(map[string]any{
		MetricDBDSNKey: dbPath2,
	}); err != nil {
		t.Fatalf("update DSN config: %v", err)
	}
	if err := Reload(context.Background()); err != nil {
		t.Fatalf("Reload with new DSN failed: %v", err)
	}
	replaced := GetStore()
	if replaced == nil || replaced == before {
		t.Fatalf("expected DSN change to activate a replacement Store instance")
	}
}
