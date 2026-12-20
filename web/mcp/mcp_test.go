package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	_ "github.com/komari-monitor/komari/web/rpc/jsonrpc"
)

func TestMain(m *testing.M) {
	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = "file:web_mcp_test?mode=memory&cache=shared"
	db := dbcore.GetDBInstance()
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	config.SetDb(db)
	os.Exit(m.Run())
}

func setupMCPRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	for _, m := range []any{
		&models.User{},
		&models.Session{},
		&models.APIKey{},
		&models.Client{},
		&models.OfflineNotification{},
	} {
		if err := db.Where("1 = 1").Delete(m).Error; err != nil {
			t.Fatalf("clean %T: %v", m, err)
		}
	}
	accounts.ResetAllSecurityRateLimits()

	if err := config.Set(config.MCPEnabledKey, true); err != nil {
		t.Fatalf("enable mcp: %v", err)
	}
	t.Cleanup(func() {
		_ = config.Set(config.MCPEnabledKey, false)
	})

	r := gin.New()
	r.GET("/api/mcp", HandleHTTP)
	r.POST("/api/mcp", HandleHTTP)
	r.DELETE("/api/mcp", HandleHTTP)
	return r
}

func callMCP(r *gin.Engine, method, bearer string, body any) *httptest.ResponseRecorder {
	var reader bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&reader).Encode(body)
	}
	req := httptest.NewRequest(method, "http://panel.test:8080/api/mcp", &reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.RemoteAddr = "192.0.2.10:12345"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMCPEndpointEnableAuthAndMethods(t *testing.T) {
	r := setupMCPRouter(t)
	user, err := accounts.CreateAccount("mcp-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	_, secretFull, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Full Key",
		Scopes:   []string{rpc.ScopeFullAdmin},
	})
	if err != nil {
		t.Fatalf("create full key: %v", err)
	}

	// Disabled check returns 403.
	if err := config.Set(config.MCPEnabledKey, false); err != nil {
		t.Fatalf("disable mcp: %v", err)
	}
	wDisabled := callMCP(r, http.MethodPost, secretFull, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if wDisabled.Code != http.StatusForbidden {
		t.Fatalf("disabled MCP status = %d, want 403", wDisabled.Code)
	}
	_ = config.Set(config.MCPEnabledKey, true)

	// Unauthenticated rejected with 401.
	if wUnauth := callMCP(r, http.MethodPost, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}); wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST status = %d, want 401", wUnauth.Code)
	}

	// GET -> 405, DELETE -> 204.
	if wGet := callMCP(r, http.MethodGet, secretFull, nil); wGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/mcp status = %d, want 405", wGet.Code)
	}
	if wDel := callMCP(r, http.MethodDelete, secretFull, nil); wDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/mcp status = %d, want 204", wDel.Code)
	}

	// initialize & notifications/initialized & ping & prompts
	wInit := callMCP(r, http.MethodPost, secretFull, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if wInit.Code != http.StatusOK {
		t.Fatalf("initialize status = %d: %s", wInit.Code, wInit.Body.String())
	}
	if wInit.Header().Get("MCP-Protocol-Version") != "2025-03-26" {
		t.Fatalf("MCP-Protocol-Version header = %q", wInit.Header().Get("MCP-Protocol-Version"))
	}

	wNotif := callMCP(r, http.MethodPost, secretFull, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if wNotif.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", wNotif.Code)
	}

	wPrompt := callMCP(r, http.MethodPost, secretFull, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "prompts/get",
		"params":  map[string]any{"name": "large-file-transfer", "arguments": map[string]string{"uuid": "n1", "path": "/tmp/a.iso", "action": "upload"}},
	})
	if wPrompt.Code != http.StatusOK || !strings.Contains(wPrompt.Body.String(), "operation=init") {
		t.Fatalf("prompts/get unexpected: %d %s", wPrompt.Code, wPrompt.Body.String())
	}
}

func TestMCPScopeFilteringMaskingAndToolCalls(t *testing.T) {
	r := setupMCPRouter(t)
	user, err := accounts.CreateAccount("mcp-ops", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	if err := dbcore.GetDBInstance().Create(&models.Client{
		UUID:   "node-mcp-1",
		Token:  "agent-secret-tok-123",
		Name:   "Tokyo Edge",
		IPv4:   "203.0.113.55",
		Remark: "ssh password=letmein",
	}).Error; err != nil {
		t.Fatalf("insert test client: %v", err)
	}

	_, secretReadMasked, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Masked ReadOnly",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("create masked key: %v", err)
	}
	_, secretTerminalMasked, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Masked Terminal",
		Scopes:   []string{rpc.ScopeTerminalAccess, rpc.ScopeNodesRead, rpc.ScopeNotificationsWrite},
	})
	if err != nil {
		t.Fatalf("create terminal key: %v", err)
	}

	// tools/list for nodes:read exposes valid tool names and excludes exec/terminal/redundant public aliases.
	wList := callMCP(r, http.MethodPost, secretReadMasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	if wList.Code != http.StatusOK {
		t.Fatalf("tools/list failed: %d %s", wList.Code, wList.Body.String())
	}
	var listResp struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	validName := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	toolSet := make(map[string]mcpTool, len(listResp.Result.Tools))
	for _, tool := range listResp.Result.Tools {
		if !validName.MatchString(tool.Name) {
			t.Fatalf("invalid MCP tool name %q", tool.Name)
		}
		toolSet[tool.Name] = tool
	}
	for _, name := range []string{"list_nodes", "get_node", "get_status", "get_traffic", "rpc_call"} {
		if _, ok := toolSet[name]; !ok {
			t.Errorf("missing %s in tools/list for nodes:read key", name)
		}
	}
	for _, name := range []string{"exec", "terminal", "update_node", "common_getNodes", "admin_listClients", "public_getVersion"} {
		if _, ok := toolSet[name]; ok {
			t.Errorf("unexpected %s in tools/list for nodes:read key", name)
		}
	}

	// Calling admin_listClients with data_masking=true masks IPv4, token, and remark.
	wCallNodes := callMCP(r, http.MethodPost, secretReadMasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_listClients", "arguments": map[string]any{}},
	})
	bodyNodes := wCallNodes.Body.String()
	if wCallNodes.Code != http.StatusOK {
		t.Fatalf("tools/call admin_listClients failed: %d %s", wCallNodes.Code, bodyNodes)
	}
	if strings.Contains(bodyNodes, "203.0.113.55") || strings.Contains(bodyNodes, "agent-secret-tok-123") || strings.Contains(bodyNodes, "letmein") {
		t.Fatalf("data masking failed on admin_listClients response: %s", bodyNodes)
	}
	if !strings.Contains(bodyNodes, "203.*.*.*") {
		t.Fatalf("expected masked IPv4 203.*.*.* in response: %s", bodyNodes)
	}

	for _, params := range []map[string]any{
		{"name": "get_node", "arguments": map[string]any{"uuid": "node-mcp-1"}},
		{"name": "rpc_call", "arguments": map[string]any{"method": "admin:getClient", "params": map[string]any{"uuid": "node-mcp-1"}}},
	} {
		w := callMCP(r, http.MethodPost, secretReadMasked, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": params,
		})
		body := w.Body.String()
		if !strings.Contains(body, "203.*.*.*") || strings.Contains(body, "203.0.113.55") || strings.Contains(body, "agent-secret-tok-123") || strings.Contains(body, "letmein") {
			t.Errorf("expected masked client for %s: %s", params["name"], body)
		}
	}

	// Calling out-of-scope admin_exec is denied.
	wExecDenied := callMCP(r, http.MethodPost, secretReadMasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_exec", "arguments": map[string]any{"command": "id", "clients": []string{"node-mcp-1"}}},
	})
	if !strings.Contains(wExecDenied.Body.String(), "exec:run") {
		t.Fatalf("expected missing scope error on admin_exec, got: %s", wExecDenied.Body.String())
	}

	// admin_fileCreateTransferToken stays unredacted for token & url and builds full origin URL.
	for _, name := range []string{"transfer_file", "admin_fileCreateTransferToken"} {
		wTransfer := callMCP(r, http.MethodPost, secretTerminalMasked, map[string]any{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params": map[string]any{
				"name": name,
				"arguments": map[string]any{
					"uuid":        "node-mcp-1",
					"path":        "/tmp/archive.tar.gz",
					"action":      "upload",
					"ttl_seconds": 1800,
				},
			},
		})
		bodyTransfer := wTransfer.Body.String()
		if wTransfer.Code != http.StatusOK || !strings.Contains(bodyTransfer, "http://panel.test:8080/api/preview/client/node-mcp-1/file/upload?preview_token=") {
			t.Fatalf("unexpected transfer token response: %d %s", wTransfer.Code, bodyTransfer)
		}
		if strings.Contains(bodyTransfer, "[REDACTED]") {
			t.Fatalf("transfer token was redacted under data_masking=true: %s", bodyTransfer)
		}
	}

	// Object-wrapped array method admin_editOfflineNotification works via MCP.
	wOff := callMCP(r, http.MethodPost, secretTerminalMasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "admin_editOfflineNotification",
			"arguments": map[string]any{
				"notifications": []map[string]any{{"client": "node-mcp-1", "enable": true, "grace_period": 120}},
			},
		},
	})
	if wOff.Code != http.StatusOK || strings.Contains(wOff.Body.String(), `"isError":true`) {
		t.Fatalf("admin_editOfflineNotification failed: %d %s", wOff.Code, wOff.Body.String())
	}

	// DB inspection/execution methods are interactive-user-only and must never be
	// exposed to or callable by API keys (including ScopeFullAdmin "*") over MCP.
	_, secretFullAll, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Full Admin MCP",
		Scopes:   []string{rpc.ScopeFullAdmin},
	})
	if err != nil {
		t.Fatalf("create full key: %v", err)
	}
	wFullList := callMCP(r, http.MethodPost, secretFullAll, map[string]any{
		"jsonrpc": "2.0",
		"id":      51,
		"method":  "tools/list",
	})
	if wFullList.Code != http.StatusOK {
		t.Fatalf("full tools/list failed: %d %s", wFullList.Code, wFullList.Body.String())
	}
	for _, forbiddenTool := range []string{"admin_dbQuery", "admin_dbExec", "admin_dbTables"} {
		if strings.Contains(wFullList.Body.String(), `"`+forbiddenTool+`"`) {
			t.Fatalf("interactive-only tool %s must not appear in MCP tools/list", forbiddenTool)
		}
		wCallForbidden := callMCP(r, http.MethodPost, secretFullAll, map[string]any{
			"jsonrpc": "2.0",
			"id":      52,
			"method":  "tools/call",
			"params":  map[string]any{"name": forbiddenTool, "arguments": map[string]any{"database": "main", "sql": "SELECT 1"}},
		})
		if !strings.Contains(wCallForbidden.Body.String(), "interactive user session") {
			t.Fatalf("expected interactive user session rejection for %s, got: %s", forbiddenTool, wCallForbidden.Body.String())
		}
	}

	// admin_getSessions must never leak raw session cookies (even when data_masking=false),
	// and under data_masking=true must also redact the opaque session ID and IP.
	rawSessionCookie, err := accounts.CreateSession(user.UUID, 3600, "test-ua", "198.51.100.77", "password")
	if err != nil {
		t.Fatalf("create test session: %v", err)
	}
	unmaskedFlag := false
	_, secretSysUnmasked, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID:    user.UUID,
		Name:        "Unmasked System Read",
		Scopes:      []string{rpc.ScopeSystemRead},
		DataMasking: &unmaskedFlag,
	})
	if err != nil {
		t.Fatalf("create unmasked system:read key: %v", err)
	}
	wSessUnmasked := callMCP(r, http.MethodPost, secretSysUnmasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      60,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_getSessions", "arguments": map[string]any{}},
	})
	bodySessUnmasked := wSessUnmasked.Body.String()
	if wSessUnmasked.Code != http.StatusOK {
		t.Fatalf("admin_getSessions unmasked failed: %d %s", wSessUnmasked.Code, bodySessUnmasked)
	}
	if strings.Contains(bodySessUnmasked, rawSessionCookie) || strings.Contains(bodySessUnmasked, accounts.HashSessionToken(rawSessionCookie)) {
		t.Fatalf("admin_getSessions leaked raw session cookie or DB hash: %s", bodySessUnmasked)
	}
	if !strings.Contains(bodySessUnmasked, accounts.SessionPublicID(rawSessionCookie)) {
		t.Fatalf("expected opaque public session ID in unmasked admin_getSessions: %s", bodySessUnmasked)
	}

	_, secretSysMasked, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Masked System Read",
		Scopes:   []string{rpc.ScopeSystemRead},
	})
	if err != nil {
		t.Fatalf("create system:read key: %v", err)
	}
	wSess := callMCP(r, http.MethodPost, secretSysMasked, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params":  map[string]any{"name": "admin_getSessions", "arguments": map[string]any{}},
	})
	bodySess := wSess.Body.String()
	if wSess.Code != http.StatusOK {
		t.Fatalf("admin_getSessions failed: %d %s", wSess.Code, bodySess)
	}
	if strings.Contains(bodySess, rawSessionCookie) || strings.Contains(bodySess, "198.51.100.77") {
		t.Fatalf("admin_getSessions leaked session cookie or IP under data_masking=true: %s", bodySess)
	}
	if !strings.Contains(bodySess, "[REDACTED]") || !strings.Contains(bodySess, "198.*.*.*") {
		t.Fatalf("expected redacted session and masked IP in admin_getSessions: %s", bodySess)
	}
}
