package metric

// Function index: L11 TestDefinitionRenderCost

// TestDefinitionRenderCost covers definition writes on all three SQL dialects.
import (
	"strings"
	"testing"
)

func TestDefinitionRenderCost(t *testing.T) {
	tbl := tables{definitions: "monitor_definitions"}
	for _, tc := range []struct {
		name          string
		d             dialect
		suffix, binds string
	}{
		{"R83SQLite", sqliteDialect{}, "updated_at_milli = excluded.updated_at_milli", "?, ?, ?, ?, ?, ?, ?, ?"},
		{"R84MySQL", mysqlDialect{}, "updated_at_milli = VALUES(updated_at_milli)", "?, ?, ?, ?, ?, ?, ?, ?"},
		{"R85Postgres", postgresDialect{}, "updated_at_milli = EXCLUDED.updated_at_milli", "$1, $2, $3, $4, $5, $6::jsonb, $7, $8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := testing.AllocsPerRun(50, func() { costText = tc.d.insertDefinitionSQL(tbl) })
			t.Logf("allocs/op %.0f", n)
			if n > 1 || !strings.HasPrefix(costText, "INSERT INTO monitor_definitions\n") || !strings.HasSuffix(costText, tc.suffix) || !strings.Contains(costText, "VALUES ("+tc.binds+")") {
				t.Fatal(n, costText)
			}
		})
	}
	t.Run("R89PlainInsert", func(t *testing.T) {
		n := testing.AllocsPerRun(50, func() { costText = insertDefinitionOnlySQL(postgresDialect{}, tbl) })
		t.Logf("allocs/op %.0f", n)
		if n > 1 || costText != "INSERT INTO monitor_definitions (name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8)" {
			t.Fatal(n, costText)
		}
	})
}
