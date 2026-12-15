package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/utils"
	jsonRpc "github.com/komari-monitor/komari/web/rpc/jsonrpc"
)

const (
	defaultProtocolVersion = "2025-03-26"
	maxMCPRequestBodyBytes = 8 * 1024 * 1024
	defaultExecWaitSeconds = 20
	defaultExecMaxOutput   = 65536
)

var supportedProtocolVersions = []string{
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

type rawJSONRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func isMCPEnabled() bool {
	enabled, err := config.GetAs[bool](config.MCPEnabledKey, false)
	return err == nil && enabled
}

// HandleHTTP implements the Stateless Streamable HTTP MCP transport endpoint (/api/mcp).
func HandleHTTP(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		c.JSON(http.StatusForbidden, rpc.ErrorResponse(nil, rpc.PermissionDenied, "MCP endpoint is disabled in server settings", nil))
		return
	}

	switch c.Request.Method {
	case http.MethodGet:
		c.Header("Allow", "POST, DELETE")
		c.JSON(http.StatusMethodNotAllowed, rpc.ErrorResponse(nil, rpc.InvalidRequest, "SSE stream GET is not supported on stateless MCP endpoint; use POST", nil))
		return
	case http.MethodDelete:
		if _, ok := requireAPIKeyMeta(c); !ok {
			return
		}
		c.Status(http.StatusNoContent)
		return
	case http.MethodPost:
		handlePOST(c)
		return
	default:
		c.Header("Allow", "GET, POST, DELETE")
		c.JSON(http.StatusMethodNotAllowed, rpc.ErrorResponse(nil, rpc.InvalidRequest, "method not allowed", nil))
	}
}

func requireAPIKeyMeta(c *gin.Context) (*rpc.ContextMeta, bool) {
	meta := jsonRpc.BuildContextMeta(c)
	if meta == nil || meta.Principal == nil || meta.Principal.Type != rpc.PrincipalAPIKey {
		c.Header("WWW-Authenticate", `Bearer realm="komari-mcp"`)
		c.JSON(http.StatusUnauthorized, rpc.ErrorResponse(nil, rpc.Unauthenticated, "valid API key required in Authorization: Bearer <key>", nil))
		return nil, false
	}
	return meta, true
}

func handlePOST(c *gin.Context) {
	meta, ok := requireAPIKeyMeta(c)
	if !ok {
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxMCPRequestBodyBytes)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, rpc.ErrorResponse(nil, rpc.InvalidRequest, "request body too large", nil))
			return
		}
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "failed to read request body", nil))
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "empty request body", nil))
		return
	}

	if requestedVer := strings.TrimSpace(c.GetHeader("MCP-Protocol-Version")); requestedVer != "" && slices.Contains(supportedProtocolVersions, requestedVer) {
		c.Header("MCP-Protocol-Version", requestedVer)
	} else {
		c.Header("MCP-Protocol-Version", defaultProtocolVersion)
	}

	if trimmed[0] == '[' {
		var batch []rawJSONRPCMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
			c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.InvalidRequest, "invalid JSON-RPC batch request", nil))
			return
		}
		responses := make([]*rpc.JsonRpcResponse, 0, len(batch))
		for i := range batch {
			if resp := processMessage(c, meta, &batch[i]); resp != nil {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			c.Status(http.StatusAccepted)
			return
		}
		c.JSON(http.StatusOK, responses)
		return
	}

	if trimmed[0] != '{' {
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "expected JSON-RPC object or array", nil))
		return
	}

	var single rawJSONRPCMessage
	if err := json.Unmarshal(trimmed, &single); err != nil {
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "invalid JSON: "+err.Error(), nil))
		return
	}
	resp := processMessage(c, meta, &single)
	if resp == nil {
		c.Status(http.StatusAccepted)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func decodeID(raw json.RawMessage) (any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	var id any
	_ = json.Unmarshal(trimmed, &id)
	return id, true
}

func processMessage(c *gin.Context, meta *rpc.ContextMeta, msg *rawJSONRPCMessage) *rpc.JsonRpcResponse {
	id, hasID := decodeID(msg.ID)
	isNotification := !hasID || strings.HasPrefix(msg.Method, "notifications/")

	if msg.JSONRPC != rpc.RPC_VERSION || strings.TrimSpace(msg.Method) == "" {
		if isNotification && !hasID {
			return nil
		}
		return rpc.ErrorResponse(id, rpc.InvalidRequest, "invalid JSON-RPC 2.0 request", nil)
	}

	if isNotification {
		return nil
	}

	switch msg.Method {
	case "initialize":
		return handleInitialize(c, id, msg.Params)
	case "ping":
		return rpc.SuccessResponse(id, map[string]any{})
	case "tools/list":
		return rpc.SuccessResponse(id, map[string]any{
			"tools": buildVisibleTools(meta.Principal),
		})
	case "tools/call":
		return handleToolCall(c, meta, id, msg.Params)
	case "prompts/list":
		return rpc.SuccessResponse(id, map[string]any{
			"prompts": listPrompts(),
		})
	case "prompts/get":
		return handlePromptGet(id, msg.Params)
	case "resources/list":
		return rpc.SuccessResponse(id, map[string]any{
			"resources": []any{},
		})
	default:
		return rpc.ErrorResponse(id, rpc.MethodNotFound, "MCP method not found: "+msg.Method, nil)
	}
}

func handleInitialize(c *gin.Context, id any, rawParams json.RawMessage) *rpc.JsonRpcResponse {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(bytes.TrimSpace(rawParams)) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return rpc.ErrorResponse(id, rpc.InvalidParams, "invalid initialize params", nil)
		}
	}

	negotiated := defaultProtocolVersion
	if v := strings.TrimSpace(params.ProtocolVersion); v != "" && slices.Contains(supportedProtocolVersions, v) {
		negotiated = v
	}
	c.Header("MCP-Protocol-Version", negotiated)

	version := strings.TrimSpace(utils.CurrentVersion)
	if version == "" {
		version = "dev"
	}

	return rpc.SuccessResponse(id, map[string]any{
		"protocolVersion": negotiated,
		"capabilities": map[string]any{
			"tools":     map[string]any{"listChanged": false},
			"prompts":   map[string]any{"listChanged": false},
			"resources": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    "komari-mcp",
			"version": version,
		},
		"instructions": "Komari MCP reuses your API key scopes and data masking setting. Tool names map directly to Komari JSON-RPC methods (namespace_method). Use admin_exec (synchronous wait_seconds supported, defaults to 20s in MCP) or admin_terminalOpen/Input/Read for persistent interactive shells, admin_fileRead/Write for small files (<=4 MiB), and admin_fileCreateTransferToken for large chunked/direct transfers.",
	})
}

func handlePromptGet(id any, rawParams json.RawMessage) *rpc.JsonRpcResponse {
	var params struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if len(bytes.TrimSpace(rawParams)) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "prompt name is required", nil)
	}
	result, ok := getPrompt(params.Name, params.Arguments)
	if !ok {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "unknown prompt: "+params.Name, nil)
	}
	return rpc.SuccessResponse(id, result)
}

func handleToolCall(c *gin.Context, meta *rpc.ContextMeta, id any, rawParams json.RawMessage) *rpc.JsonRpcResponse {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(bytes.TrimSpace(rawParams)) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "tool name is required", nil)
	}

	method := resolveRPCMethod(params.Name)
	if method == "" {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "unknown tool: "+params.Name, nil)
	}
	if !rpc.CheckPrincipal(meta.Principal, method) {
		if rpc.IsUserSessionOnly(method) {
			return rpc.ErrorResponse(id, rpc.PermissionDenied, fmt.Sprintf("This operation requires an interactive user session (%s)", method), nil)
		}
		reqScope := rpc.RequiredScope(method)
		if reqScope != "" {
			return rpc.ErrorResponse(id, rpc.PermissionDenied, fmt.Sprintf("API key lacks required scope %q for %s", reqScope, method), nil)
		}
		return rpc.ErrorResponse(id, rpc.PermissionDenied, fmt.Sprintf("API key lacks required permission for %s", method), nil)
	}

	args := make(map[string]any, len(params.Arguments))
	for k, v := range params.Arguments {
		args[k] = v
	}
	if method == "admin:exec" {
		if _, exists := args["wait_seconds"]; !exists {
			args["wait_seconds"] = defaultExecWaitSeconds
		}
		if _, exists := args["max_output_bytes"]; !exists {
			args["max_output_bytes"] = defaultExecMaxOutput
		}
	}

	rpcReq := &rpc.JsonRpcRequest{
		Version: rpc.RPC_VERSION,
		Method:  method,
		Params:  args,
		ID:      id,
	}
	rpcResp := jsonRpc.Dispatch(c.Request.Context(), meta, rpcReq)
	if rpcResp == nil {
		return rpc.SuccessResponse(id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "null"}},
		})
	}
	if rpcResp.Error != nil {
		errText := fmt.Sprintf("RPC error (%d): %s", rpcResp.Error.Code, rpcResp.Error.Message)
		if rpcResp.Error.Data != nil {
			if dataJSON, err := json.Marshal(rpcResp.Error.Data); err == nil && len(dataJSON) > 0 && string(dataJSON) != "null" {
				errText += "\n" + string(dataJSON)
			}
		}
		return rpc.SuccessResponse(id, map[string]any{
			"isError": true,
			"content": []map[string]any{{"type": "text", "text": errText}},
		})
	}

	text := formatToolResultText(rpcResp.Result)
	toolResult := map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	}
	if structured, ok := asStructuredObject(rpcResp.Result); ok {
		toolResult["structuredContent"] = structured
	}
	return rpc.SuccessResponse(id, toolResult)
}

func formatToolResultText(v any) string {
	if v == nil {
		return "null"
	}
	pretty, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		raw, err2 := json.Marshal(v)
		if err2 != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(raw)
	}
	if len(pretty) > 256*1024 {
		compact, err2 := json.Marshal(v)
		if err2 == nil {
			return string(compact)
		}
	}
	return string(pretty)
}

func asStructuredObject(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	return obj, true
}
