package metric

// Function index: L11 writeCases

// writeCases verifies writer SQL and optional read columns against the stored format.
import (
	"strings"
	"testing"
)

func writeCases(t testing.TB) []costCase {
	parts := strings.Split(normalizedRollupColumns[1:len(normalizedRollupColumns)-1], ", ")
	var cases []costCase
	cases = append(cases, costCase{"R61ColumnJoin", 1, func() {
		costText = joinSQL(parts)
		if costText != normalizedRollupColumns[1:len(normalizedRollupColumns)-1] {
			t.Fatal(costText)
		}
	}})
	for _, c := range []struct {
		name   string
		driver Driver
		want   string
	}{{"R62IgnoreSQLite", DriverSQLite, "INSERT OR IGNORE INTO t (id) VALUES (?)"}, {"R63IgnoreMySQL", DriverMySQL, "INSERT IGNORE INTO t (id) VALUES (?)"}, {"R64IgnorePG", DriverPostgreSQL, "INSERT INTO t (id) VALUES (?) ON CONFLICT DO NOTHING"}} {
		s := Store{cfg: Config{Driver: c.driver}}
		cases = append(cases, costCase{c.name, 1, func() {
			costText = s.insertIgnoreSQL("t", "(id)", "(?)")
			if costText != c.want {
				t.Fatal(costText)
			}
		}})
	}
	cases = append(cases, costCase{"R65Projection", 1, func() {
		costText = rollupReadColumns(127)
		if costText != "r.series_id, r.bucket_milli, r.count, r.sum, r.sum_sq, r.min_val, r.max_val, r.first_val, r.first_ts_milli, r.last_val, r.last_ts_milli, r.digest" {
			t.Fatal(costText)
		}
	}})
	return cases
}
