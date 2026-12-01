package metric

// Function index: L8 dialectCostCases

// dialectCostCases compares exact SQL text including escaped quote characters and bind positions.
import "testing"

func dialectCostCases(t testing.TB) []costCase {
	pg := postgresDialect{}
	col, key, ph := "s.tags", "it's", "$12"
	tables := tables{definitions: "defs"}
	text := func(want string, render func() string) func() {
		return func() {
			costText = render()
			if costText != want {
				t.Fatalf("%q, want %q", costText, want)
			}
		}
	}
	return []costCase{
		{"R43Bind", 1, text("$1024", func() string { return pg.placeholder(1024) })},
		{"R44JSONBind", 1, text("$1024::jsonb", func() string { return pg.jsonPlaceholder(1024) })},
		{"R45SQLiteTag", 3, text(`json_extract(s.tags, '$."it''s"') = $12`, func() string { return (sqliteDialect{}).jsonExtractEquals(col, key, ph) })},
		{"R46MySQLTag", 3, text(`JSON_UNQUOTE(JSON_EXTRACT(s.tags, '$."it''s"')) = $12`, func() string { return (mysqlDialect{}).jsonExtractEquals(col, key, ph) })},
		{"R47PostgresTag", 2, text(`s.tags->>'it''s' = $12`, func() string { return pg.jsonExtractEquals(col, key, ph) })},
		{"R48DefinitionInsert", 2, text(`INSERT INTO defs (name, type, unit, description, retention_days, metadata, created_at_milli, updated_at_milli) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, func() string { return insertDefinitionOnlySQL(sqliteDialect{}, tables) })},
	}
}
