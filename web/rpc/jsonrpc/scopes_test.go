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
		if !rpc.HasExplicitMethodScope(method) {
			t.Errorf("admin RPC method %q is missing an explicit scope registration in web/rpc/jsonrpc/scopes.go", method)
		}
	}
	if adminCount == 0 {
		t.Fatal("no admin:* RPC methods registered")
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
