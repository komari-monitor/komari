package jsonrpc

import (
	"context"
	"testing"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestValidateReadOnlyQuerySQL(t *testing.T) {
	valid := []string{
		"SELECT 1",
		"  -- leading comment\nSELECT 1;",
		"/* block comment */ WITH cte AS (SELECT 1 AS n) SELECT n FROM cte",
		"EXPLAIN QUERY PLAN SELECT 1",
		"VALUES (1, 2)",
		"SELECT 'a;b''c'",
	}
	for _, sqlText := range valid {
		if err := validateReadOnlyQuerySQL(sqlText); err != nil {
			t.Fatalf("validateReadOnlyQuerySQL(%q) unexpectedly failed: %v", sqlText, err)
		}
	}

	invalid := []string{
		"",
		"   -- comment only",
		"INSERT INTO sessions(uuid, session, expires) VALUES ('u', 's', '2099-01-01')",
		"UPDATE users SET two_factor = ''",
		"DELETE FROM users",
		"DROP TABLE users",
		"PRAGMA query_only = OFF",
		"ATTACH DATABASE '/tmp/pwn.db' AS pwn",
		"SELECT 1; DELETE FROM users",
		"SELECT '\\'; DELETE FROM users; --'",
		"/* unterminated comment SELECT 1",
	}
	for _, sqlText := range invalid {
		if err := validateReadOnlyQuerySQL(sqlText); err == nil {
			t.Fatalf("validateReadOnlyQuerySQL(%q) unexpectedly succeeded", sqlText)
		}
	}
}

func TestAdminDBQueryEnforcesReadOnlyAndEngineProtection(t *testing.T) {
	// Ensure main DB is initialized.
	_ = dbcore.GetDBInstance()
	userMeta := &rpc.ContextMeta{
		Principal: rpc.NewUserPrincipal("admin-dbquery-test"),
	}

	// Legitimate read-only SELECT succeeds for interactive user.
	resp := Dispatch(context.Background(), userMeta, &rpc.JsonRpcRequest{
		Version: rpc.RPC_VERSION,
		ID:      1,
		Method:  "admin:dbQuery",
		Params:  map[string]any{"database": "main", "sql": "SELECT 42 AS answer"},
	})
	if resp.Error != nil {
		t.Fatalf("read-only SELECT failed: %+v", resp.Error)
	}

	// Write DML is rejected at validation layer.
	writeResp := Dispatch(context.Background(), userMeta, &rpc.JsonRpcRequest{
		Version: rpc.RPC_VERSION,
		ID:      2,
		Method:  "admin:dbQuery",
		Params:  map[string]any{"database": "main", "sql": "UPDATE users SET two_factor = ''"},
	})
	if writeResp.Error == nil || writeResp.Error.Code != rpc.InvalidParams {
		t.Fatalf("write query via admin:dbQuery got %+v, want InvalidParams", writeResp)
	}

	// Engine-level read-only handle also rejects DML even when called directly.
	rows, release, err := dbcore.QueryReadOnlyContext(context.Background(), "CREATE TABLE should_not_exist (id INT)")
	if err == nil {
		_ = rows.Close()
		release()
		t.Fatal("dbcore.QueryReadOnlyContext allowed DDL write statement")
	}
}
