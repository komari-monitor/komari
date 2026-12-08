package rpc

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	ScopeFullAdmin          = "*"
	ScopeNodesRead          = "nodes:read"
	ScopeNodesWrite         = "nodes:write"
	ScopeTasksRead          = "tasks:read"
	ScopeTasksWrite         = "tasks:write"
	ScopeExecRun            = "exec:run"
	ScopeTerminalAccess     = "terminal:access"
	ScopeNotificationsRead  = "notifications:read"
	ScopeNotificationsWrite = "notifications:write"
	ScopeSystemRead         = "system:read"
	ScopeSystemWrite        = "system:write"
)

type ScopeDefinition struct {
	ID        string   `json:"id"`
	Group     string   `json:"group"`
	Implies   []string `json:"implies,omitempty"`
	Dangerous bool     `json:"dangerous"`
}

var allScopeDefinitions = []ScopeDefinition{
	{ID: ScopeNodesRead, Group: "nodes"},
	{ID: ScopeNodesWrite, Group: "nodes", Implies: []string{ScopeNodesRead}},
	{ID: ScopeTasksRead, Group: "tasks"},
	{ID: ScopeTasksWrite, Group: "tasks", Implies: []string{ScopeTasksRead}},
	{ID: ScopeExecRun, Group: "operations", Dangerous: true},
	{ID: ScopeTerminalAccess, Group: "operations", Dangerous: true},
	{ID: ScopeNotificationsRead, Group: "notifications"},
	{ID: ScopeNotificationsWrite, Group: "notifications", Implies: []string{ScopeNotificationsRead}},
	{ID: ScopeSystemRead, Group: "system"},
	{ID: ScopeSystemWrite, Group: "system", Implies: []string{ScopeSystemRead}, Dangerous: true},
	{
		ID:        ScopeFullAdmin,
		Group:     "admin",
		Dangerous: true,
		Implies: []string{
			ScopeNodesRead, ScopeNodesWrite,
			ScopeTasksRead, ScopeTasksWrite,
			ScopeExecRun, ScopeTerminalAccess,
			ScopeNotificationsRead, ScopeNotificationsWrite,
			ScopeSystemRead, ScopeSystemWrite,
		},
	},
}

var validScopeSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(allScopeDefinitions))
	for _, s := range allScopeDefinitions {
		m[s.ID] = struct{}{}
	}
	return m
}()

var scopeImplies = map[string][]string{
	ScopeNodesWrite:         {ScopeNodesRead},
	ScopeTasksWrite:         {ScopeTasksRead},
	ScopeNotificationsWrite: {ScopeNotificationsRead},
	ScopeSystemWrite:        {ScopeSystemRead},
}

var (
	muMethodScopes sync.RWMutex
	methodScopes   = map[string]string{}
)

// AllScopes returns a copy of all available API key scope definitions.
func AllScopes() []ScopeDefinition {
	out := make([]ScopeDefinition, len(allScopeDefinitions))
	for i, def := range allScopeDefinitions {
		var implies []string
		if len(def.Implies) > 0 {
			implies = make([]string, len(def.Implies))
			copy(implies, def.Implies)
		}
		out[i] = ScopeDefinition{
			ID:        def.ID,
			Group:     def.Group,
			Implies:   implies,
			Dangerous: def.Dangerous,
		}
	}
	return out
}

// IsValidScope checks whether s is a supported API key scope identifier.
func IsValidScope(s string) bool {
	_, ok := validScopeSet[s]
	return ok
}

// NormalizeScopes trims, deduplicates, validates, and canonicalizes a scope list.
func NormalizeScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if !IsValidScope(s) {
			return nil, fmt.Errorf("invalid scope: %s", s)
		}
		if s == ScopeFullAdmin {
			return []string{ScopeFullAdmin}, nil
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	slices.Sort(out)
	return out, nil
}

// ScopeGrants reports whether a granted scope satisfies the required scope.
func ScopeGrants(granted, required string) bool {
	if required == "" {
		return true
	}
	if granted == ScopeFullAdmin || granted == required {
		return true
	}
	for _, implied := range scopeImplies[granted] {
		if implied == required {
			return true
		}
	}
	return false
}

// RegisterMethodScope registers the required scope for an RPC method.
func RegisterMethodScope(method, scope string) {
	muMethodScopes.Lock()
	methodScopes[method] = scope
	muMethodScopes.Unlock()
}

// RequiredScope returns the required scope for an admin RPC method.
// Unregistered methods fail closed to ScopeFullAdmin ("*").
func RequiredScope(method string) string {
	muMethodScopes.RLock()
	scope, ok := methodScopes[method]
	muMethodScopes.RUnlock()
	if !ok || scope == "" {
		return ScopeFullAdmin
	}
	return scope
}

// HasExplicitMethodScope reports whether method has an explicit scope registered.
func HasExplicitMethodScope(method string) bool {
	muMethodScopes.RLock()
	_, ok := methodScopes[method]
	muMethodScopes.RUnlock()
	return ok
}
