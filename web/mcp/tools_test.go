package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func invokeTool(t *testing.T, p *rpc.Principal, name string, args map[string]any) *rpc.JsonRpcResponse {
	t.Helper()
	params, err := json.Marshal(map[string]any{"name": name, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	c := &gin.Context{Request: httptest.NewRequest(http.MethodPost, "/api/mcp", nil)}
	return handleToolCall(c, &rpc.ContextMeta{Principal: p}, 1, params)
}

func structuredResult(t *testing.T, resp *rpc.JsonRpcResponse) map[string]any {
	t.Helper()
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	obj, ok := resp.Result.(map[string]any)["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("expected structured tool result, got %v", resp.Result)
	}
	return obj
}

func TestToolCatalog(t *testing.T) {
	base := "list_nodes get_status query_metrics list_metrics get_ping_records list_ping_tasks rpc_call"
	for _, tc := range []struct{ scope, extra string }{
		{rpc.ScopeNodesRead, "get_node get_traffic"},
		{rpc.ScopeNodesWrite, "get_node get_traffic update_node"},
		{rpc.ScopeExecRun, "exec"},
		{rpc.ScopeTerminalAccess, "terminal read_file write_file transfer_file"},
		{rpc.ScopeTasksRead, "get_task"},
		{rpc.ScopeSystemRead, "get_settings get_logs"},
		{rpc.ScopeFullAdmin, "get_node get_traffic update_node exec terminal read_file write_file transfer_file get_task get_settings update_settings get_logs send_notification"},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			p := rpc.NewScopedAPIKeyPrincipal("", "", []string{tc.scope})
			tools := buildVisibleTools(p)
			var got []string
			for _, tool := range tools {
				got = append(got, tool.Name)
				if tool.Name == "terminal" || tool.Name == "rpc_call" {
					if tool.Annotations["readOnlyHint"] != false || tool.Annotations["destructiveHint"] != true {
						t.Errorf("unsafe annotations for %s: %v", tool.Name, tool.Annotations)
					}
				}
				if tool.Name == "terminal" {
					props := tool.InputSchema["properties"].(map[string]any)
					actions := props["action"].(map[string]any)["enum"].([]string)
					if !slices.Equal(actions, strings.Fields("open input read close list list_recoverable terminate")) || !reflect.DeepEqual(tool.InputSchema["required"], []string{"action"}) {
						t.Errorf("terminal schema: %v", tool.InputSchema)
					}
					for _, field := range strings.Fields("uuid request_id request_ids client_id input ctrl rows cols keepalive_seconds cursor wait_ms") {
						if props[field] == nil {
							t.Errorf("missing terminal field %s", field)
						}
					}
				}
			}
			want := strings.Fields(base + " " + tc.extra)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			data, err := json.Marshal(tools)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%d tools, %d bytes", len(tools), len(data))
		})
	}
}

func TestRPCDiscoveryAndPermissions(t *testing.T) {
	for _, scope := range []string{rpc.ScopeFullAdmin, rpc.ScopeNodesRead, rpc.ScopeExecRun, rpc.ScopeTerminalAccess} {
		t.Run(scope, func(t *testing.T) {
			p := rpc.NewScopedAPIKeyPrincipal("", "", []string{scope})
			result := structuredResult(t, invokeTool(t, p, "rpc_call", map[string]any{"action": "list"}))
			var got, want []string
			for _, v := range result["methods"].([]any) {
				m := v.(map[string]any)
				if len(m) != 2 || m["summary"] == nil {
					t.Fatalf("expected concise method summary: %v", m)
				}
				got = append(got, m["method"].(string))
			}
			for _, m := range rpc.ListRegisteredMethods() {
				if rpc.CheckPrincipal(p, m.Method) {
					want = append(want, m.Method)
					continue
				}
				for _, action := range []string{"describe", "call"} {
					resp := invokeTool(t, p, "rpc_call", map[string]any{"action": action, "method": m.Method})
					if resp.Error == nil || resp.Error.Code != rpc.PermissionDenied {
						t.Errorf("expected permission denial for %s %s, got %+v", action, m.Method, resp)
					}
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			t.Logf("found all %d authorized methods", len(got))
		})
	}
}

func TestRPCCallDynamicMethod(t *testing.T) {
	const method = "admin:mcpTestEcho"
	p := rpc.NewAPIKeyPrincipal()
	err := rpc.RegisterWithMeta(method, func(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
		return map[string]any{"echo": req.Params}, nil
	}, &rpc.MethodMeta{
		Summary: "Repeat arguments", Description: "Echo the supplied arguments.",
		Params:  []rpc.ParamMeta{{Name: "value", Type: "integer", Required: true}},
		Example: map[string]int{"value": 12}, Returns: "object",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rpc.Unregister(method) })
	for _, query := range []string{"MCPtestEcho", "REPEAT argu"} {
		result := structuredResult(t, invokeTool(t, p, "rpc_call", map[string]any{"action": "list", "query": query}))
		methods := result["methods"].([]any)
		if len(methods) != 1 || methods[0].(map[string]any)["method"] != method {
			t.Fatalf("search %s: %v", query, methods)
		}
	}
	desc := structuredResult(t, invokeTool(t, p, "rpc_call", map[string]any{"action": "describe", "method": method}))
	if desc["returns"] != "object" || desc["description"] != "Echo the supplied arguments." || desc["example"] == nil || desc["scope"] != "*" {
		t.Fatalf("incomplete description: %v", desc)
	}
	schema := desc["inputSchema"].(map[string]any)
	if !reflect.DeepEqual(schema["required"], []any{"value"}) || schema["properties"].(map[string]any)["value"].(map[string]any)["type"] != "integer" {
		t.Fatalf("wrong input schema: %v", schema)
	}
	for _, params := range []any{map[string]any{"value": float64(12)}, []any{float64(5)}} {
		res := structuredResult(t, invokeTool(t, p, "rpc_call", map[string]any{"method": method, "params": params}))
		if !reflect.DeepEqual(res["echo"], params) {
			t.Fatalf("params changed: %v", res)
		}
	}
	if !rpc.Unregister(method) {
		t.Fatal("unregister failed")
	}
	if resp := invokeTool(t, p, "rpc_call", map[string]any{"method": method}); resp.Error == nil || resp.Error.Code != rpc.MethodNotFound {
		t.Fatalf("stale method: %+v", resp)
	}
}

func TestRPCCallValidation(t *testing.T) {
	p := rpc.NewAPIKeyPrincipal()
	for _, args := range []map[string]any{
		{}, {"method": 42}, {"action": "describe"}, {"action": "list", "query": 123},
		{"method": "common:getVersion", "unexpected": true}, {"action": false, "method": "common:getVersion"}, {"action": "bad"}, {"method": "admin:getClient", "params": "wrong"},
	} {
		if resp := invokeTool(t, p, "rpc_call", args); resp.Error == nil || resp.Error.Code != rpc.InvalidParams {
			t.Errorf("invalid args %v: %+v", args, resp)
		}
	}
	for _, method := range []string{"rpc.help", "rpc.methods", "rpc.version", "missing", "admin_fileRead"} {
		for _, action := range []string{"describe", "call"} {
			if resp := invokeTool(t, p, "rpc_call", map[string]any{"action": action, "method": method}); resp.Error == nil || resp.Error.Code != rpc.MethodNotFound {
				t.Errorf("%s %s: %+v", action, method, resp)
			}
		}
	}
	res := invokeTool(t, p, "rpc_call", map[string]any{"method": "admin:getClient"})
	if res.Error != nil || res.Result.(map[string]any)["isError"] != true {
		t.Errorf("expected RPC handler error, got %+v", res)
	}
}

func TestRemoteTools(t *testing.T) {
	p := rpc.NewScopedAPIKeyPrincipal("", "", []string{rpc.ScopeTerminalAccess})
	execOnly := rpc.NewScopedAPIKeyPrincipal("", "", []string{rpc.ScopeExecRun})
	for action, method := range map[string]string{
		"open": "admin:terminalOpen", "input": "admin:terminalInput", "read": "admin:terminalRead",
		"close": "admin:terminalClose", "list": "admin:terminalList", "list_recoverable": "admin:listRecoverableTerminalSessions", "terminate": "admin:terminateTerminalSessions",
	} {
		if routeMethod(terminalActions, action) != method {
			t.Fatalf("wrong route for %s", action)
		}
		args := map[string]any{"request_id": "no-such-session", "input": "test", "wait_ms": 0}
		want := invokeTool(t, p, method, args)
		args["action"] = action
		got := invokeTool(t, p, "terminal", args)
		if got.Error != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("terminal %s: %+v, want %+v", action, got, want)
		}
		if resp := invokeTool(t, execOnly, "terminal", args); resp.Error == nil || resp.Error.Code != rpc.PermissionDenied {
			t.Errorf("exec-only key allowed terminal %s", action)
		}
	}
	for _, action := range []any{nil, "exec", 42} {
		if resp := invokeTool(t, p, "terminal", map[string]any{"action": action}); resp.Error == nil || resp.Error.Code != rpc.InvalidParams {
			t.Errorf("bad action accepted: %v", action)
		}
	}
	move := structuredResult(t, invokeTool(t, p, "rpc_call", map[string]any{"action": "describe", "method": "admin:fileMove"}))
	if move["scope"] != rpc.ScopeTerminalAccess {
		t.Errorf("wrong file scope: %v", move)
	}
	if resp := invokeTool(t, p, "exec", nil); resp.Error == nil || resp.Error.Code != rpc.PermissionDenied {
		t.Error("terminal-only key allowed exec")
	}
	args := map[string]any{"clients": []string{"a", "b"}}
	applyExecDefaults(args)
	if args["wait_seconds"] != 20 || args["max_output_bytes"] != 65536 || !reflect.DeepEqual(args["clients"], []string{"a", "b"}) {
		t.Fatalf("exec defaults: %v", args)
	}
	args["wait_seconds"], args["max_output_bytes"] = 0, 128
	applyExecDefaults(args)
	if args["wait_seconds"] != 0 || args["max_output_bytes"] != 128 {
		t.Fatalf("exec overrides lost: %v", args)
	}
}

func TestRPCCallIPAndAudit(t *testing.T) {
	r := setupMCPRouter(t)
	user, err := accounts.CreateAccount("mcp-audit", "Strong-password1")
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{
		"name": "rpc_call", "arguments": map[string]any{"action": "call", "method": "admin:addClient", "params": map[string]any{"name": "MCP-audit-test"}},
	}}
	for _, ip := range []string{"192.0.2.11", "192.0.2.10"} {
		key, secret, err := accounts.CreateAPIKey(accounts.CreateAPIKeyInput{
			UserUUID: user.UUID, Name: "Audit " + ip, AllowedIPs: []string{ip}, Scopes: []string{rpc.ScopeNodesWrite},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := callMCP(r, http.MethodPost, secret, req)
		if ip == "192.0.2.11" {
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("IP restriction: %d %s", w.Code, w.Body.String())
			}
			continue
		}
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "structuredContent") {
			t.Fatalf("call failed: %d %s", w.Code, w.Body.String())
		}
		var entry models.Log
		if err := dbcore.GetDBInstance().Where("uuid = ?", key.ID).Order("id desc").First(&entry).Error; err != nil {
			t.Fatal(err)
		}
		if entry.IP != ip || !strings.Contains(entry.Message, "Create client: MCP-audit-test(") {
			t.Fatalf("audit context missing: %+v", entry)
		}
	}
}

func TestInstructionsAndPrompts(t *testing.T) {
	read := rpc.NewScopedAPIKeyPrincipalWithMasking("", "", []string{rpc.ScopeNodesRead}, true)
	full := rpc.NewAPIKeyPrincipal()
	for _, p := range []*rpc.Principal{read, full} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		resp := processMessage(c, &rpc.ContextMeta{Principal: p}, &rawJSONRPCMessage{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "initialize"})
		text := resp.Result.(map[string]any)["instructions"].(string)
		if !strings.Contains(text, "rpc_call") || !strings.Contains(text, "Granted scopes: "+p.APIKeyScopes[0]) {
			t.Errorf("missing instructions: %s", text)
		}
		if p == read {
			if len(listPrompts(p)) != 1 || !strings.Contains(text, "Data masking: enabled") || strings.Contains(text, "terminal") || strings.Contains(text, "exec") {
				t.Errorf("read-only instructions: %s", text)
			}
		} else if len(listPrompts(p)) != 3 || !strings.Contains(text, "Data masking: disabled") || !strings.Contains(text, "exec") || !strings.Contains(text, "terminal") {
			t.Errorf("full instructions: %s", text)
		}
		for name, hints := range map[string][]string{
			"node-diagnostics":    {"list_nodes", "get_status", "query_metrics"},
			"large-file-transfer": {"transfer_file", "read_file", "write_file"},
			"interactive-shell":   {"terminal", "request_id"},
		} {
			prompt, ok := getPrompt(p, name, nil)
			if p == read && name != "node-diagnostics" {
				if ok {
					t.Errorf("unexpected prompt %s", name)
				}
				continue
			}
			data, _ := json.Marshal(prompt)
			body := string(data)
			if !ok || strings.Contains(body, "admin_") || strings.Contains(body, "common_") {
				t.Errorf("invalid prompt: %s", body)
			}
			for _, hint := range hints {
				if !strings.Contains(body, hint) {
					t.Errorf("%s missing %s", name, hint)
				}
			}
			if name == "node-diagnostics" {
				for _, hint := range []string{"exec", "read_file", "get_logs"} {
					if strings.Contains(body, hint) != (p == full) {
						t.Errorf("incorrect %s hint: %s", hint, body)
					}
				}
			}
		}
	}
}
