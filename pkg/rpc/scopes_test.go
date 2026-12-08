package rpc

import (
	"slices"
	"testing"
)

func TestNormalizeScopes(t *testing.T) {
	if _, err := NormalizeScopes(nil); err == nil {
		t.Fatal("expected error for empty scope list")
	}
	if _, err := NormalizeScopes([]string{"nodes:read", "invalid:scope"}); err == nil {
		t.Fatal("expected error for invalid scope")
	}
	got, err := NormalizeScopes([]string{" tasks:read ", " nodes:read ", "tasks:read", "nodes:read"})
	if err != nil {
		t.Fatalf("NormalizeScopes: %v", err)
	}
	if !slices.Equal(got, []string{ScopeNodesRead, ScopeTasksRead}) {
		t.Fatalf("got %v", got)
	}
	collapsed, err := NormalizeScopes([]string{ScopeNodesRead, ScopeFullAdmin, ScopeExecRun})
	if err != nil {
		t.Fatalf("NormalizeScopes wildcard: %v", err)
	}
	if !slices.Equal(collapsed, []string{ScopeFullAdmin}) {
		t.Fatalf("collapsed = %v, want [*]", collapsed)
	}
}

func TestPrincipalHasScopeAndCheckPrincipal(t *testing.T) {
	RegisterMethodScope("admin:scopeTestRead", ScopeNodesRead)
	RegisterMethodScope("admin:scopeTestExec", ScopeExecRun)

	user := NewUserPrincipal("u1")
	if !user.HasScope(ScopeExecRun) {
		t.Fatal("interactive user principal should satisfy every scope")
	}

	writeKey := NewScopedAPIKeyPrincipal("k1", "Node Manager", []string{ScopeNodesWrite})
	if !writeKey.HasScope(ScopeNodesRead) {
		t.Fatal("nodes:write should imply nodes:read")
	}
	if writeKey.HasScope(ScopeExecRun) {
		t.Fatal("nodes:write must not grant exec:run")
	}
	if !CheckPrincipal(writeKey, "admin:scopeTestRead") {
		t.Fatal("expected nodes:write key to pass admin:scopeTestRead")
	}
	if CheckPrincipal(writeKey, "admin:scopeTestExec") {
		t.Fatal("expected nodes:write key to be denied admin:scopeTestExec")
	}
	if CheckPrincipal(writeKey, "admin:unregisteredScopeTestMethod") {
		t.Fatal("unregistered admin method must fail closed to *")
	}

	fullKey := NewScopedAPIKeyPrincipal("k2", "Full", []string{ScopeFullAdmin})
	if !CheckPrincipal(fullKey, "admin:scopeTestExec") || !CheckPrincipal(fullKey, "admin:unregisteredScopeTestMethod") {
		t.Fatal("* scope key should satisfy all admin methods")
	}
}
