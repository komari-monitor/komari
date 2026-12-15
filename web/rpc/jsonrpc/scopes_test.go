package jsonrpc

import (
	"context"
	"strings"
	"testing"

	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestAllAdminRPCMethodsHaveExplicitScope(t *testing.T) {
	methods := rpc.ListMethods()
	adminCount := 0
	for _, method := range methods {
		if !strings.HasPrefix(method, "admin:") {
			continue
		}
		adminCount++
		if !rpc.HasExplicitMethodScope(method) && !rpc.IsUserSessionOnly(method) {
			t.Errorf("admin RPC method %q is missing an explicit scope or user-session-only registration in web/rpc/jsonrpc/scopes.go", method)
		}
	}
	if adminCount == 0 {
		t.Fatal("no admin:* RPC methods registered")
	}
}

func TestDatabaseRPCMethodsRequireInteractiveUserSession(t *testing.T) {
	dbMethods := []string{"admin:dbTables", "admin:dbQuery", "admin:dbExec"}
	apiKeyPrincipals := []*rpc.Principal{
		rpc.NewScopedAPIKeyPrincipal("k-read", "System Read", []string{rpc.ScopeSystemRead}),
		rpc.NewScopedAPIKeyPrincipal("k-write", "System Write", []string{rpc.ScopeSystemWrite}),
		rpc.NewScopedAPIKeyPrincipal("k-full", "Full Admin", []string{rpc.ScopeFullAdmin}),
	}
	for _, method := range dbMethods {
		if !rpc.IsUserSessionOnly(method) {
			t.Fatalf("expected %s to be user-session-only", method)
		}
		for _, p := range apiKeyPrincipals {
			resp := Dispatch(context.Background(), &rpc.ContextMeta{Principal: p}, &rpc.JsonRpcRequest{
				Version: rpc.RPC_VERSION,
				ID:      1,
				Method:  method,
				Params:  map[string]any{"database": "main", "sql": "SELECT 1"},
			})
			if resp.Error == nil || resp.Error.Code != rpc.PermissionDenied {
				t.Fatalf("%s with %s got resp=%+v, want PermissionDenied", method, p.APIKeyName, resp)
			}
			if !strings.Contains(resp.Error.Message, "interactive user session") {
				t.Fatalf("%s error message = %q, want interactive user session hint", method, resp.Error.Message)
			}
		}
		if !rpc.CheckPrincipal(rpc.NewUserPrincipal("admin-1"), method) {
			t.Fatalf("%s should be permitted for interactive user principal", method)
		}
	}
	if !rpc.IsSensitive("admin:dbExec") {
		t.Fatal("admin:dbExec must require sensitive 2FA")
	}
}

func TestScopedAPIKeyDispatchRejectionMessage(t *testing.T) {
	meta := &rpc.ContextMeta{
		Principal: rpc.NewScopedAPIKeyPrincipal("key-1", "Read Only", []string{rpc.ScopeNodesRead}),
	}
	req := &rpc.JsonRpcRequest{
		Version: rpc.RPC_VERSION,
		ID:      1,
		Method:  "admin:exec",
		Params:  map[string]any{"command": "whoami", "clients": []string{"c1"}},
	}
	resp := Dispatch(context.Background(), meta, req)
	if resp.Error == nil {
		t.Fatal("expected permission denied error")
	}
	if resp.Error.Code != rpc.PermissionDenied {
		t.Fatalf("error code = %d, want %d", resp.Error.Code, rpc.PermissionDenied)
	}
	if !strings.Contains(resp.Error.Message, rpc.ScopeExecRun) {
		t.Fatalf("error message %q should mention required scope %q", resp.Error.Message, rpc.ScopeExecRun)
	}
}
