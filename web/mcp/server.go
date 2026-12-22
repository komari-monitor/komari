package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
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
		if _, ok := requireAPIKeyMeta(c); !ok {
			return
		}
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
	if meta != nil && meta.Principal != nil && meta.Principal.Type == rpc.PrincipalAPIKey {
		return meta, true
	}
	expectedResource := mcpResourceURL(c)
	res, retryAfter, err := accounts.AuthenticateMCPOAuthAccessTokenChecked(c.GetHeader("Authorization"), c.ClientIP(), expectedResource, true)
	if err == nil && res != nil {
		if meta == nil {
			meta = &rpc.ContextMeta{}
		}
		meta.Principal = rpc.NewScopedAPIKeyPrincipalWithMasking(res.ID, "MCP OAuth: "+res.ClientName, res.Scopes, res.DataMasking)
		meta.Permission = rpc.RoleAdmin
		return meta, true
	}
	if errors.Is(err, accounts.ErrMCPOAuthRateLimited) {
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		c.JSON(http.StatusTooManyRequests, rpc.ErrorResponse(nil, rpc.InvalidRequest, "too many invalid OAuth token attempts; retry later", nil))
		return nil, false
	}
	c.Header("WWW-Authenticate", mcpWWWAuthenticateHeader(c))
	c.JSON(http.StatusUnauthorized, rpc.ErrorResponse(nil, rpc.Unauthenticated, "valid API key or OAuth access token required in Authorization: Bearer <token>", nil))
	return nil, false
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
		return handleInitialize(c, meta.Principal, id, msg.Params)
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
			"prompts": listPrompts(meta.Principal),
		})
	case "prompts/get":
		return handlePromptGet(meta.Principal, id, msg.Params)
	case "resources/list":
		return rpc.SuccessResponse(id, map[string]any{
			"resources": []any{},
		})
	default:
		return rpc.ErrorResponse(id, rpc.MethodNotFound, "MCP method not found: "+msg.Method, nil)
	}
}

func handleInitialize(c *gin.Context, p *rpc.Principal, id any, rawParams json.RawMessage) *rpc.JsonRpcResponse {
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
		"instructions": instructions(p),
	})
}

func instructions(p *rpc.Principal) string {
	lines := []string{
		"Komari monitors and manages servers. Prefer dedicated tools for node status and metrics. Start with read-only diagnostics and confirm destructive operations with the user.",
	}
	if rpc.CheckPrincipal(p, "admin:exec") {
		lines = append(lines, "Use exec for shell commands and routine filesystem operations. Commands and results are logged. Never embed sensitive file contents.")
	}
	if rpc.CheckPrincipal(p, "admin:terminalOpen") {
		lines = append(lines, "Use terminal for persistent shells, read_file and write_file for text or binary content, and transfer_file for large transfers.")
	}
	masking := "disabled"
	if p.DataMasking {
		masking = "enabled"
	}
	lines = append(lines,
		"For other operations use rpc_call with action=list to search authorized methods, describe to inspect arguments, or call (default) to invoke a method with params.",
		"Granted scopes: "+strings.Join(p.APIKeyScopes, ", "),
		"Data masking: "+masking,
	)
	return strings.Join(lines, "\n")
}

func handlePromptGet(p *rpc.Principal, id any, rawParams json.RawMessage) *rpc.JsonRpcResponse {
	var params struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if len(bytes.TrimSpace(rawParams)) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		return rpc.ErrorResponse(id, rpc.InvalidParams, "prompt name is required", nil)
	}
	result, ok := getPrompt(p, params.Name, params.Arguments)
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

	params.Name = strings.TrimSpace(params.Name)
	args := params.Arguments
	if args == nil {
		args = map[string]any{}
	}
	var method string
	switch params.Name {
	case "rpc_call":
		return handleRPCCall(c, meta, id, args)
	case "terminal":
		action, _ := args["action"].(string)
		method = routeMethod(terminalActions, action)
		if method == "" {
			return rpc.ErrorResponse(id, rpc.InvalidParams, "missing or unknown terminal action", nil)
		}
		delete(args, "action")
	default:
		method = routeMethod(shortcuts, params.Name)
		if method == "" {
			// Accept raw RPC and legacy MCP names without advertising them.
			method = resolveRPCMethod(params.Name)
		}
		if method == "" {
			return rpc.ErrorResponse(id, rpc.InvalidParams, "unknown tool: "+params.Name, nil)
		}
	}

	if denied := checkToolPermission(meta.Principal, id, method); denied != nil {
		return denied
	}
	if method == "admin:exec" {
		applyExecDefaults(args)
	}
	return dispatchTool(c, meta, id, method, args)
}

func applyExecDefaults(args map[string]any) {
	if _, exists := args["wait_seconds"]; !exists {
		args["wait_seconds"] = defaultExecWaitSeconds
	}
	if _, exists := args["max_output_bytes"]; !exists {
		args["max_output_bytes"] = defaultExecMaxOutput
	}
}

func checkToolPermission(p *rpc.Principal, id any, method string) *rpc.JsonRpcResponse {
	if rpc.CheckPrincipal(p, method) {
		return nil
	}
	if rpc.IsUserSessionOnly(method) {
		return rpc.ErrorResponse(id, rpc.PermissionDenied, fmt.Sprintf("This operation requires an interactive user session (%s)", method), nil)
	}
	if rpc.RequiredRole(method) == rpc.RoleAdmin {
		return rpc.ErrorResponse(id, rpc.PermissionDenied, fmt.Sprintf("API key lacks required scope %q for %s", rpc.RequiredScope(method), method), nil)
	}
	return rpc.ErrorResponse(id, rpc.PermissionDenied, "API key lacks required permission for "+method, nil)
}

func dispatchTool(c *gin.Context, meta *rpc.ContextMeta, id any, method string, args any) *rpc.JsonRpcResponse {
	rpcResp := jsonRpc.Dispatch(c.Request.Context(), meta, rpc.NewRequest(id, method, args))
	if rpcResp == nil {
		return toolSuccess(id, nil)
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

	return toolSuccess(id, rpcResp.Result)
}

func toolSuccess(id, result any) *rpc.JsonRpcResponse {
	text := formatToolResultText(result)
	toolResult := map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	}
	if structured, ok := asStructuredObject(result); ok {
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
