package mcp

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/pkg/rpc"
)

type methodSummary struct {
	Method  string `json:"method"`
	Summary string `json:"summary"`
}

func searchMethods(p *rpc.Principal, query string) []methodSummary {
	query = strings.ToLower(strings.TrimSpace(query))
	found := make([]methodSummary, 0)
	for _, m := range rpc.ListRegisteredMethods() {
		if !rpc.CheckPrincipal(p, m.Method) {
			continue
		}
		if query == "" || strings.Contains(strings.ToLower(m.Method), query) || strings.Contains(strings.ToLower(m.Meta.Summary), query) {
			found = append(found, methodSummary{m.Method, m.Meta.Summary})
		}
	}
	return found
}

func describeMethod(m rpc.RegisteredMethod) map[string]any {
	details := map[string]any{
		"method":      m.Method,
		"summary":     m.Meta.Summary,
		"description": m.Meta.Description,
		"inputSchema": buildInputSchema(m.Meta),
		"returns":     m.Meta.Returns,
	}
	if rpc.RequiredRole(m.Method) == rpc.RoleAdmin {
		details["scope"] = rpc.RequiredScope(m.Method)
	}
	if m.Meta.Example != nil {
		details["example"] = m.Meta.Example
	}
	return details
}

// Use the non-internal registry even for explicit calls. The built-in
// rpc.help and rpc.methods do not filter by the caller's permissions.
func handleRPCCall(c *gin.Context, meta *rpc.ContextMeta, id any, args map[string]any) *rpc.JsonRpcResponse {
	for key := range args {
		switch key {
		case "action", "query", "method", "params":
		default:
			return rpc.ErrorResponse(id, rpc.InvalidParams, "unexpected rpc_call argument: "+key+" (put RPC arguments in params)", nil)
		}
	}
	action := "call"
	if raw, exists := args["action"]; exists {
		action, _ = raw.(string)
	}
	switch action {
	case "list":
		query, ok := args["query"].(string)
		if !ok && args["query"] != nil {
			return rpc.ErrorResponse(id, rpc.InvalidParams, "query must be a string", nil)
		}
		return toolSuccess(id, map[string]any{"methods": searchMethods(meta.Principal, query)})
	case "describe", "call":
	default:
		return rpc.ErrorResponse(id, rpc.InvalidParams, "action must be list, describe or call", nil)
	}

	method, _ := args["method"].(string)
	method = strings.TrimSpace(method)
	if method == "" {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "method is required", nil)
	}
	for _, m := range rpc.ListRegisteredMethods() {
		if m.Method != method {
			continue
		}
		if denied := checkToolPermission(meta.Principal, id, method); denied != nil {
			return denied
		}
		if action == "describe" {
			return toolSuccess(id, describeMethod(m))
		}
		params := args["params"]
		switch params.(type) {
		case nil:
			params = map[string]any{}
		case map[string]any, []any:
		default:
			return rpc.ErrorResponse(id, rpc.InvalidParams, "params must be an object or array", nil)
		}
		return dispatchTool(c, meta, id, method, params)
	}
	return rpc.ErrorResponse(id, rpc.MethodNotFound, "unknown RPC method: "+method, nil)
}
