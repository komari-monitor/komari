package mcp

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"

	"github.com/komari-monitor/komari/pkg/rpc"
)

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

func mcpToolName(method string) string {
	name := strings.ReplaceAll(strings.TrimSpace(method), ":", "_")
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isValid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
		if isValid {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	sanitized := b.String()
	if len(sanitized) <= 64 {
		return sanitized
	}
	sum := sha1.Sum([]byte(method))
	suffix := "_" + hex.EncodeToString(sum[:4])
	return sanitized[:64-len(suffix)] + suffix
}

func resolveRPCMethod(toolName string) string {
	trimmed := strings.TrimSpace(toolName)
	if trimmed == "" {
		return ""
	}
	methods := rpc.ListRegisteredMethods()
	for _, m := range methods {
		if m.Method == trimmed {
			return m.Method
		}
	}
	for _, m := range methods {
		if mcpToolName(m.Method) == trimmed {
			return m.Method
		}
	}
	return ""
}

// Only these shortcuts are advertised. Other registered business methods
// remain callable through rpc_call and their legacy MCP names.
type toolRoute struct {
	name, method string
}

var shortcuts = []toolRoute{
	{"list_nodes", "common:getNodes"},
	{"get_node", "admin:getClient"},
	{"get_status", "common:getNodesLatestStatus"},
	{"get_traffic", "admin:getClientTraffic"},
	{"update_node", "admin:editClient"},
	{"query_metrics", "public:queryMetrics"},
	{"list_metrics", "public:listMetricDefinitions"},
	{"get_ping_records", "public:getPingRecords"},
	{"list_ping_tasks", "public:getPublicPingTasks"},
	{"exec", "admin:exec"},
	{"read_file", "admin:fileRead"},
	{"write_file", "admin:fileWrite"},
	{"transfer_file", "admin:fileCreateTransferToken"},
	{"get_task", "admin:getTaskById"},
	{"get_settings", "admin:getSettings"},
	{"update_settings", "admin:editSettings"},
	{"get_logs", "admin:getLogs"},
	{"send_notification", "admin:sendNotification"},
}

var terminalActions = []toolRoute{
	{"open", "admin:terminalOpen"},
	{"input", "admin:terminalInput"},
	{"read", "admin:terminalRead"},
	{"close", "admin:terminalClose"},
	{"list", "admin:terminalList"},
	{"list_recoverable", "admin:listRecoverableTerminalSessions"},
	{"terminate", "admin:terminateTerminalSessions"},
}

func routeMethod(routes []toolRoute, name string) string {
	for _, route := range routes {
		if route.name == name {
			return route.method
		}
	}
	return ""
}

func buildVisibleTools(p *rpc.Principal) []mcpTool {
	authorized := make(map[string]rpc.MethodMeta)
	for _, m := range rpc.ListRegisteredMethods() {
		if rpc.CheckPrincipal(p, m.Method) {
			authorized[m.Method] = m.Meta
		}
	}

	tools := make([]mcpTool, 0, len(shortcuts)+2)
	for _, route := range shortcuts {
		meta, ok := authorized[route.method]
		if !ok {
			continue
		}
		desc := meta.Summary
		switch route.name {
		case "exec":
			desc = "Run a shell command on one or more nodes. Defaults to 20s wait and 64 KiB output per node. Set wait_seconds=0 for async."
		case "update_settings":
			desc = "Update settings by passing key/value pairs directly."
		}
		tools = append(tools, mcpTool{
			Name:        route.name,
			Description: desc,
			InputSchema: buildInputSchema(meta),
			Annotations: buildToolAnnotations(route.method),
		})
	}
	if terminal, ok := terminalTool(authorized); ok {
		tools = append(tools, terminal)
	}
	return append(tools, rpcCallTool())
}

func terminalTool(authorized map[string]rpc.MethodMeta) (mcpTool, bool) {
	// Keep one flat object for MCP clients. Required fields depend on the
	// selected action and are validated by its RPC handler.
	var actions []string
	var merged rpc.MethodMeta
	seen := make(map[string]bool)
	for _, route := range terminalActions {
		meta, ok := authorized[route.method]
		if !ok {
			continue
		}
		actions = append(actions, route.name)
		for _, param := range meta.Params {
			if seen[param.Name] {
				continue
			}
			seen[param.Name] = true
			param.Required = false
			switch param.Name {
			case "uuid":
				param.Description = "Required for open, optional filter for list and list_recoverable"
			case "request_id":
				param.Description = "Session ID from open, required for input, read and close"
			case "wait_ms":
				param.Description = "Output wait for input or read (max 30000 ms)"
			case "cols", "rows":
				param.Description = "PTY size for open or input"
			}
			merged.Params = append(merged.Params, param)
		}
	}
	if len(actions) == 0 {
		return mcpTool{}, false
	}
	merged.Params = append(merged.Params, rpc.ParamMeta{Name: "action", Type: strings.Join(actions, "|"), Required: true})
	return mcpTool{
		Name:        "terminal",
		Description: "Manage persistent PTY sessions. Use uuid to open, request_id to interact or close, and request_id or request_ids to terminate recoverable sessions.",
		InputSchema: buildInputSchema(merged),
		Annotations: buildToolAnnotations("terminal"),
	}, true
}

func rpcCallTool() mcpTool {
	return mcpTool{
		Name:        "rpc_call",
		Description: "Find authorized RPC methods by name or summary (list), inspect a method's schema (describe), or invoke it (call, default).",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "describe", "call"}, "default": "call"},
				"query":  map[string]any{"type": "string", "description": "Optional keyword for list"},
				"method": map[string]any{"type": "string", "description": "Exact RPC name required for describe and call"},
				"params": map[string]any{"type": []string{"object", "array"}, "description": "Named or positional RPC arguments for call"},
			},
		},
		Annotations: buildToolAnnotations("rpc_call"),
	}
}

func buildInputSchema(meta rpc.MethodMeta) map[string]any {
	props := make(map[string]any, len(meta.Params))
	var required []string

	for _, param := range meta.Params {
		propSchema := schemaForParamType(param.Type)
		if param.Description != "" {
			propSchema["description"] = param.Description
		}
		props[param.Name] = propSchema
		if param.Required {
			required = append(required, param.Name)
		}
	}

	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": meta.AdditionalParams,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func schemaForParamType(rawType string) map[string]any {
	t := strings.ToLower(strings.TrimSpace(rawType))
	if strings.Contains(t, "|") {
		parts := strings.Split(t, "|")
		enums := make([]string, 0, len(parts))
		for _, part := range parts {
			if p := strings.TrimSpace(part); p != "" {
				enums = append(enums, p)
			}
		}
		if len(enums) > 0 {
			return map[string]any{"type": "string", "enum": enums}
		}
	}

	switch t {
	case "bool", "boolean":
		return map[string]any{"type": "boolean"}
	case "int", "integer", "uint":
		return map[string]any{"type": "integer"}
	case "number", "float", "float64":
		return map[string]any{"type": "number"}
	case "string[]", "[]string":
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	case "integer[]", "int[]", "uint[]":
		return map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}
	case "object[]":
		return map[string]any{"type": "array", "items": map[string]any{"type": "object"}}
	case "any[]":
		return map[string]any{"type": "array"}
	case "object":
		return map[string]any{"type": "object"}
	default:
		return map[string]any{"type": "string"}
	}
}

func buildToolAnnotations(method string) map[string]any {
	var readOnly, destructive, idempotent bool
	switch method {
	case "terminal", "rpc_call", "admin:exec":
		destructive = true
	case "admin:fileWrite":
		destructive, idempotent = true, true
	case "admin:editClient", "admin:editSettings":
		idempotent = true
	case "admin:fileRead", "admin:getClient", "admin:getClientTraffic", "admin:getTaskById", "admin:getSettings", "admin:getLogs":
		readOnly = true
	default:
		readOnly = strings.HasPrefix(method, "common:") || strings.HasPrefix(method, "public:")
	}
	return map[string]any{
		"readOnlyHint":    readOnly,
		"destructiveHint": destructive,
		"idempotentHint":  readOnly || idempotent,
	}
}
