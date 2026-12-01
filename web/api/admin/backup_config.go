package admin

// A restored local snapshot lives in data/metrics.db even when the original was stored elsewhere.
import (
	"database/sql"
	"github.com/komari-monitor/komari/internal/metricstore"
)

func useArchivedMetricPath(mainSnapshot string) error {
	db, err := sql.Open("sqlite3", mainSnapshot)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO configs (key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, metricstore.MetricDBDSNKey, `"./data/metrics.db"`)
	return err
}
