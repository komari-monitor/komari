package mcp

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/komari-monitor/komari/pkg/rpc"
)

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

// redundantPublicAliases mirrors read-only public:* methods that already have a
// richer common:* counterpart exposed to API key principals.
var redundantPublicAliases = map[string]struct{}{
	"public:getMe":                  {},
	"public:getVersion":             {},
	"public:getNodesInformation":    {},
	"public:getClientRecentRecords": {},
	"public:getRecordsByUUID":       {},
}

func isRedundantPublicAlias(method string) bool {
	_, ok := redundantPublicAliases[method]
	return ok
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

func buildVisibleTools(p *rpc.Principal) []mcpTool {
	methods := rpc.ListRegisteredMethods()
	tools := make([]mcpTool, 0, len(methods))
	for _, m := range methods {
		if isRedundantPublicAlias(m.Method) {
			continue
		}
		if !rpc.CheckPrincipal(p, m.Method) {
			continue
		}
		tools = append(tools, buildMCPTool(m))
	}
	return tools
}

func buildMCPTool(m rpc.RegisteredMethod) mcpTool {
	desc := strings.TrimSpace(m.Meta.Summary)
	if extra := strings.TrimSpace(m.Meta.Description); extra != "" && extra != desc {
		if desc != "" {
			desc += "\n\n" + extra
		} else {
			desc = extra
		}
	}
	if m.HasScope && m.Scope != "" {
		desc += "\n[Scope: " + m.Scope + "]"
	}
	if ret := strings.TrimSpace(m.Meta.Returns); ret != "" {
		desc += "\nReturns: " + ret
	}
	if m.Meta.Example != nil {
		if raw, err := json.Marshal(m.Meta.Example); err == nil {
			desc += "\nExample: " + string(raw)
		}
	}

	return mcpTool{
		Name:        mcpToolName(m.Method),
		Description: desc,
		InputSchema: buildInputSchema(m.Meta),
		Annotations: buildToolAnnotations(m.Method),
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

var readOnlyMethods = []string{
	"common:",
	"public:",
	"admin:get",
	"admin:list",
	"admin:dbQuery",
	"admin:dbTables",
	"admin:fileList",
	"admin:fileStat",
	"admin:fileRead",
	"admin:fileSearch",
	"admin:terminalList",
	"admin:terminalRead",
	"admin:testGeoip",
}

var destructiveMethods = []string{
	"admin:remove",
	"admin:delete",
	"admin:clear",
	"admin:vacuum",
	"admin:exec",
	"admin:dbExec",
	"admin:fileDelete",
	"admin:terminalClose",
	"admin:terminateTerminalSessions",
	"admin:resetClientTrafficCycle",
}

func buildToolAnnotations(method string) map[string]any {
	readOnly := false
	for _, prefix := range readOnlyMethods {
		if strings.HasPrefix(method, prefix) {
			readOnly = true
			break
		}
	}
	if readOnly {
		return map[string]any{
			"readOnlyHint":    true,
			"destructiveHint": false,
			"idempotentHint":  true,
		}
	}

	destructive := false
	for _, prefix := range destructiveMethods {
		if strings.HasPrefix(method, prefix) {
			destructive = true
			break
		}
	}
	return map[string]any{
		"readOnlyHint":    false,
		"destructiveHint": destructive,
		"idempotentHint":  slices.Contains([]string{"admin:fileWrite", "admin:editClient", "admin:editSettings"}, method),
	}
}
