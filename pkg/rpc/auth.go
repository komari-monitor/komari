package rpc

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	RoleGuest        = "guest"
	RoleClient       = "client"
	RoleAdmin        = "admin"
	DefaultNamespace = "common"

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

var roleLevel = map[string]int{RoleGuest: 0, RoleClient: 1, RoleAdmin: 2}

func levelOf(role string) int { return roleLevel[role] }

// PrincipalType identifies the caller authentication class.
type PrincipalType int

const (
	PrincipalAnonymous PrincipalType = iota
	PrincipalAgent
	PrincipalUser
	PrincipalAPIKey
)

type Principal struct {
	Type         PrincipalType
	UserUUID     string
	ClientUUID   string
	IsAPIKey     bool
	APIKeyID     string
	APIKeyName   string
	APIKeyScopes []string
	DataMasking  bool
	Roles        []string
}

func NewAnonymousPrincipal() *Principal {
	return &Principal{Type: PrincipalAnonymous, Roles: []string{RoleGuest}}
}

func NewAgentPrincipal(clientUUID string) *Principal {
	return &Principal{Type: PrincipalAgent, ClientUUID: clientUUID, Roles: []string{RoleClient}}
}

func NewUserPrincipal(userUUID string) *Principal {
	return &Principal{Type: PrincipalUser, UserUUID: userUUID, Roles: []string{RoleAdmin}}
}

func NewAPIKeyPrincipal() *Principal {
	return NewScopedAPIKeyPrincipal("00000000-0000-0000-0000-000000000000", "Legacy API Key", []string{ScopeFullAdmin})
}

func NewScopedAPIKeyPrincipal(id, name string, scopes []string) *Principal {
	return NewScopedAPIKeyPrincipalWithMasking(id, name, scopes, false)
}

func NewScopedAPIKeyPrincipalWithMasking(id, name string, scopes []string, dataMasking bool) *Principal {
	return &Principal{
		Type:         PrincipalAPIKey,
		IsAPIKey:     true,
		APIKeyID:     id,
		APIKeyName:   name,
		APIKeyScopes: slices.Clone(scopes),
		DataMasking:  dataMasking,
		Roles:        []string{RoleAdmin},
	}
}

func PrincipalFromRole(role string) *Principal {
	switch role {
	case RoleClient:
		return &Principal{Type: PrincipalAgent, Roles: []string{RoleClient}}
	case RoleAdmin:
		return &Principal{Type: PrincipalUser, Roles: []string{RoleAdmin}}
	default:
		return NewAnonymousPrincipal()
	}
}

func (p *Principal) HasScope(required string) bool {
	if p == nil {
		return false
	}
	switch p.Type {
	case PrincipalUser:
		return true
	case PrincipalAPIKey:
		if required == "" {
			return true
		}
		for _, granted := range p.APIKeyScopes {
			if ScopeGrants(granted, required) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (p *Principal) PrimaryRole() string {
	if p == nil || len(p.Roles) == 0 {
		return RoleGuest
	}
	bestRole, bestLevel := p.Roles[0], levelOf(p.Roles[0])
	for _, r := range p.Roles[1:] {
		if lv := levelOf(r); lv > bestLevel {
			bestRole, bestLevel = r, lv
		}
	}
	return bestRole
}

func (p *Principal) HasRole(role string) bool {
	return p != nil && slices.Contains(p.Roles, role)
}

// --- API Key Scopes ---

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

var scopeIndex = func() map[string]ScopeDefinition {
	m := make(map[string]ScopeDefinition, len(allScopeDefinitions))
	for _, s := range allScopeDefinitions {
		m[s.ID] = s
	}
	return m
}()

func AllScopes() []ScopeDefinition {
	out := make([]ScopeDefinition, len(allScopeDefinitions))
	for i, def := range allScopeDefinitions {
		def.Implies = slices.Clone(def.Implies)
		out[i] = def
	}
	return out
}

func IsValidScope(s string) bool {
	_, ok := scopeIndex[s]
	return ok
}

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

func ScopeGrants(granted, required string) bool {
	if required == "" || granted == ScopeFullAdmin || granted == required {
		return true
	}
	return slices.Contains(scopeIndex[granted].Implies, required)
}

// --- Declarative ACL ---

type aclRule struct {
	pattern     string
	minRole     string
	specificity int
}

var (
	muACL   sync.RWMutex
	aclList []aclRule
)

func init() {
	Allow("*", RoleAdmin)
	Allow("common:*", RoleGuest)
	Allow("guest:*", RoleGuest)
	Allow("rpc.*", RoleGuest)
	Allow("rpc:*", RoleGuest)
	Allow("client:*", RoleClient)
	Allow("admin:*", RoleAdmin)
}

func NamespaceOf(method string) string {
	if ns, _, ok := strings.Cut(method, ":"); ok {
		return ns
	}
	return DefaultNamespace
}

func Allow(pattern, minRole string) {
	spec := 1 << 20
	if strings.ContainsRune(pattern, '*') {
		spec = len(pattern) - strings.Count(pattern, "*")
	}
	rule := aclRule{pattern: pattern, minRole: minRole, specificity: spec}
	muACL.Lock()
	defer muACL.Unlock()
	for i := range aclList {
		if aclList[i].pattern == pattern {
			aclList[i] = rule
			return
		}
	}
	aclList = append(aclList, rule)
}

func RegisterNamespace(namespace, requiredRole string) {
	Allow(namespace+":*", requiredRole)
}

func wildcardMatch(pattern, s string) bool {
	p, str, star, strBackup := 0, 0, -1, 0
	for str < len(s) {
		switch {
		case p < len(pattern) && pattern[p] == s[str]:
			p++
			str++
		case p < len(pattern) && pattern[p] == '*':
			star, strBackup = p, str
			p++
		case star != -1:
			p = star + 1
			strBackup++
			str = strBackup
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

func RequiredRole(method string) string {
	if !strings.ContainsRune(method, ':') && !strings.HasPrefix(method, "rpc.") {
		method = DefaultNamespace + ":" + method
	}
	muACL.RLock()
	defer muACL.RUnlock()
	bestSpec, bestRole, matched := -1, RoleAdmin, false
	for i := range aclList {
		r := &aclList[i]
		if !wildcardMatch(r.pattern, method) {
			continue
		}
		if r.specificity > bestSpec || (r.specificity == bestSpec && levelOf(r.minRole) > levelOf(bestRole)) {
			bestSpec, bestRole, matched = r.specificity, r.minRole, true
		}
	}
	if !matched {
		return RoleAdmin
	}
	return bestRole
}

func CheckPermission(group, method string) bool {
	return CheckPrincipal(PrincipalFromRole(group), method)
}

// CheckPrincipal checks set-membership capability of p against method's required role
// and (for API keys calling admin methods) required scope.
func CheckPrincipal(p *Principal, method string) bool {
	if p == nil {
		p = NewAnonymousPrincipal()
	}
	minRole := RequiredRole(method)
	if minRole == RoleGuest {
		return true
	}
	if !p.HasRole(minRole) {
		return false
	}
	if IsUserSessionOnly(method) {
		return p.Type == PrincipalUser
	}
	if p.IsAPIKey && minRole == RoleAdmin {
		return p.HasScope(RequiredScope(method))
	}
	return true
}
