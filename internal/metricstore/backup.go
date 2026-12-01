package metricstore

// SnapshotSQLite exports the active local store, including committed WAL pages.
import (
	"context"
	"github.com/komari-monitor/komari/pkg/metric"
)

func SnapshotSQLite(ctx context.Context, destination string) error {
	if err := storeOperations.AcquireShared(ctx); err != nil {
		return err
	}
	defer storeOperations.ReleaseShared()
	s := GetStore()
	if s == nil {
		return ErrStoreNotInitialized
	}
	if s.Driver() != metric.DriverSQLite {
		return nil
	}
	_, err := s.ExecContext(ctx, "VACUUM INTO ?", destination)
	return err
}
