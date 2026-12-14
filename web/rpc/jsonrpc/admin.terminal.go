package jsonrpc

import (
	"context"
	"strings"

	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api/terminal"
)

func init() {
	RegisterWithGroupAndMeta("listRecoverableTerminalSessions", rpc.RoleAdmin, adminListRecoverableTerminalSessions, &rpc.MethodMeta{
		Name:        "admin:listRecoverableTerminalSessions",
		Summary:     "List recoverable terminal sessions where the browser disconnected",
		Description: "Returns request IDs of terminal sessions whose browser side is disconnected while the session remains retained (agent connected or waiting reconnect).",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: false, Description: "Optional client UUID filter"},
		},
		Returns: "RecoverableSession[] ({ request_id, uuid, agent_connected })",
	})
	RegisterWithGroupAndMeta("terminateTerminalSessions", rpc.RoleAdmin, adminTerminateTerminalSessions, &rpc.MethodMeta{
		Name:        "admin:terminateTerminalSessions",
		Summary:     "Terminate recoverable terminal sessions",
		Description: "Terminates browser-disconnected terminal sessions owned by the caller and sends terminate to connected agents.",
		Params: []rpc.ParamMeta{
			{Name: "request_ids", Type: "string[]", Required: false, Description: "Terminal request IDs to terminate"},
			{Name: "request_id", Type: "string", Required: false, Description: "Single terminal request ID to terminate"},
			{Name: "client_id", Type: "string", Required: false, Description: "Optional browser client ID allowing termination of a session still attached to the same tab"},
		},
		Returns: "{ terminated: string[] }",
	})
	regMeta("terminalOpen", adminTerminalOpen, rpc.MethodMeta{
		Summary:     "Open a persistent interactive headless PTY session on a client",
		Description: "Starts an interactive shell session (Linux bash/sh or Windows PowerShell) with customizable keepalive duration (default 1800s / 30m). Use admin:terminalInput and admin:terminalRead to interact.",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Target client UUID"},
			{Name: "keepalive_seconds", Type: "integer", Description: "Idle keepalive timeout in seconds (default 1800 / 30m, range 10..86400)"},
			{Name: "cols", Type: "integer", Description: "Initial terminal columns (default 120)"},
			{Name: "rows", Type: "integer", Description: "Initial terminal rows (default 36)"},
			{Name: "shell_integration", Type: "boolean", Description: "Enable shell integration escape markers (default false)"},
			{Name: "wait_ready_seconds", Type: "integer", Description: "Seconds to wait for agent PTY attachment (default 10, max 30)"},
		},
		Returns: "HeadlessSessionSnapshot",
	})
	regMeta("terminalInput", adminTerminalInput, rpc.MethodMeta{
		Summary:     "Send input, control keys, or resize to an interactive headless terminal",
		Description: "Writes text or control keys (e.g. ctrl='c') to a headless PTY session and optionally waits briefly (wait_ms) to return resulting output.",
		Params: []rpc.ParamMeta{
			{Name: "request_id", Type: "string", Required: true, Description: "Headless session request_id returned by admin:terminalOpen"},
			{Name: "input", Type: "string", Description: "Raw characters or command to send"},
			{Name: "append_newline", Type: "boolean", Description: "Append Enter ('\\r', compatible with Unix PTY and Windows ConPTY) after input when true"},
			{Name: "ctrl", Type: "string", Description: "Optional control key name (e.g. 'c', 'd', 'z', 'l', 'enter', 'tab', 'esc')"},
			{Name: "cols", Type: "integer", Description: "Optional new terminal width in columns"},
			{Name: "rows", Type: "integer", Description: "Optional new terminal height in rows"},
			{Name: "wait_ms", Type: "integer", Description: "Milliseconds to wait for output after sending input (default 1000 when input sent, max 30000)"},
			{Name: "idle_ms", Type: "integer", Description: "Quiet settle window in milliseconds once output starts arriving (default 250)"},
			{Name: "strip_ansi", Type: "boolean", Description: "Strip ANSI escape sequences from returned output (default true)"},
			{Name: "keepalive_seconds", Type: "integer", Description: "Optional updated keepalive duration in seconds"},
		},
		Returns: "HeadlessReadResult ({ request_id, uuid, agent_connected, closed, bytes_sent, cursor, dropped_bytes, bytes_read, output, keepalive_seconds, expires_at, meta? })",
	})
	regMeta("terminalRead", adminTerminalRead, rpc.MethodMeta{
		Summary:     "Read buffered output from an interactive headless terminal",
		Description: "Reads incremental output since cursor (or stored read cursor) and refreshes the session keepalive timer.",
		Params: []rpc.ParamMeta{
			{Name: "request_id", Type: "string", Required: true, Description: "Headless session request_id"},
			{Name: "cursor", Type: "integer", Description: "Optional monotonic byte offset to read from (defaults to last read cursor)"},
			{Name: "max_bytes", Type: "integer", Description: "Maximum raw bytes to read (default 65536, max 524288)"},
			{Name: "wait_ms", Type: "integer", Description: "Milliseconds to wait for new output (default 0, max 30000)"},
			{Name: "idle_ms", Type: "integer", Description: "Quiet settle window in milliseconds once output arrives (default 250)"},
			{Name: "strip_ansi", Type: "boolean", Description: "Strip ANSI escape sequences (default true)"},
			{Name: "keepalive_seconds", Type: "integer", Description: "Optional updated keepalive duration in seconds"},
		},
		Returns: "HeadlessReadResult",
	})
	regMeta("terminalClose", adminTerminalClose, rpc.MethodMeta{
		Summary: "Close an interactive headless terminal session",
		Params: []rpc.ParamMeta{
			{Name: "request_id", Type: "string", Required: true, Description: "Headless session request_id to close"},
		},
		Returns: "{ closed: boolean, request_id: string }",
	})
	regMeta("terminalList", adminTerminalList, rpc.MethodMeta{
		Summary: "List active interactive headless terminal sessions",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Description: "Optional client UUID filter"},
		},
		Returns: "{ sessions: HeadlessSessionSnapshot[] }",
	})
}

func callerTerminalIdentity(ctx context.Context) (userUUID string, isAPIKey bool) {
	meta := rpc.MetaFromContext(ctx)
	if meta == nil {
		return "", false
	}
	if meta.Principal != nil {
		if meta.Principal.IsAPIKey {
			return "", true
		}
		if meta.Principal.UserUUID != "" {
			return meta.Principal.UserUUID, false
		}
	}
	return meta.UserUUID, false
}

func adminListRecoverableTerminalSessions(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	if req != nil {
		if err := req.BindParams(&params); err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid params: "+err.Error(), nil)
		}
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	return terminal.ListRecoverableSessions(userUUID, isAPIKey, strings.TrimSpace(params.UUID)), nil
}

func adminTerminateTerminalSessions(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		RequestIDs []string `json:"request_ids"`
		RequestID  string   `json:"request_id"`
		ClientID   string   `json:"client_id"`
	}
	if req == nil || req.BindParams(&params) != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "request_ids or request_id is required", nil)
	}
	ids := make([]string, 0, len(params.RequestIDs)+1)
	for _, id := range params.RequestIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	if trimmed := strings.TrimSpace(params.RequestID); trimmed != "" {
		ids = append(ids, trimmed)
	}
	if len(ids) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "request_ids or request_id is required", nil)
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	terminated := terminal.TerminateRecoverableSessionsWithClientID(userUUID, isAPIKey, ids, params.ClientID)
	return map[string]any{"terminated": terminated}, nil
}

func adminTerminalOpen(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID             string `json:"uuid"`
		KeepaliveSeconds int    `json:"keepalive_seconds"`
		Cols             int    `json:"cols"`
		Rows             int    `json:"rows"`
		ShellIntegration bool   `json:"shell_integration"`
		WaitReadySeconds *int   `json:"wait_ready_seconds"`
	}
	if req == nil || req.BindParams(&params) != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "invalid terminalOpen parameters", nil)
	}
	uuid := strings.TrimSpace(params.UUID)
	if uuid == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if _, err := clients.GetClientByUUID(uuid); err != nil {
		return nil, rpc.MakeError(rpc.NotFound, "client not found", nil)
	}

	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	_, ip := auditActor(ctx)
	snap, err := terminal.OpenHeadless(ctx, terminal.OpenHeadlessOptions{
		ClientUUID:       uuid,
		UserUUID:         userUUID,
		IsAPIKey:         isAPIKey,
		RequesterIP:      ip,
		KeepaliveSeconds: params.KeepaliveSeconds,
		Cols:             params.Cols,
		Rows:             params.Rows,
		ShellIntegration: params.ShellIntegration,
		WaitReadySeconds: params.WaitReadySeconds,
	})
	if err != nil {
		return nil, headlessTerminalError(err)
	}
	return snap, nil
}

func adminTerminalInput(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		RequestID        string `json:"request_id"`
		Input            string `json:"input"`
		AppendNewline    bool   `json:"append_newline"`
		Ctrl             string `json:"ctrl"`
		Cols             int    `json:"cols"`
		Rows             int    `json:"rows"`
		WaitMS           *int   `json:"wait_ms"`
		IdleMS           *int   `json:"idle_ms"`
		StripANSI        *bool  `json:"strip_ansi"`
		KeepaliveSeconds *int   `json:"keepalive_seconds"`
	}
	if req == nil || req.BindParams(&params) != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "invalid terminalInput parameters", nil)
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	res, err := terminal.InputHeadless(ctx, terminal.InputHeadlessOptions{
		RequestID:        params.RequestID,
		UserUUID:         userUUID,
		IsAPIKey:         isAPIKey,
		Input:            params.Input,
		AppendNewline:    params.AppendNewline,
		Ctrl:             params.Ctrl,
		Cols:             params.Cols,
		Rows:             params.Rows,
		WaitMS:           params.WaitMS,
		IdleMS:           params.IdleMS,
		StripANSI:        params.StripANSI,
		KeepaliveSeconds: params.KeepaliveSeconds,
	})
	if err != nil {
		return nil, headlessTerminalError(err)
	}
	return res, nil
}

func adminTerminalRead(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		RequestID        string `json:"request_id"`
		Cursor           *int64 `json:"cursor"`
		MaxBytes         int    `json:"max_bytes"`
		WaitMS           int    `json:"wait_ms"`
		IdleMS           *int   `json:"idle_ms"`
		StripANSI        *bool  `json:"strip_ansi"`
		KeepaliveSeconds *int   `json:"keepalive_seconds"`
	}
	if req == nil || req.BindParams(&params) != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "invalid terminalRead parameters", nil)
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	res, err := terminal.ReadHeadless(ctx, terminal.ReadHeadlessOptions{
		RequestID:        params.RequestID,
		UserUUID:         userUUID,
		IsAPIKey:         isAPIKey,
		Cursor:           params.Cursor,
		MaxBytes:         params.MaxBytes,
		WaitMS:           params.WaitMS,
		IdleMS:           params.IdleMS,
		StripANSI:        params.StripANSI,
		KeepaliveSeconds: params.KeepaliveSeconds,
	})
	if err != nil {
		return nil, headlessTerminalError(err)
	}
	return res, nil
}

func adminTerminalClose(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		RequestID string `json:"request_id"`
	}
	if req == nil || req.BindParams(&params) != nil || strings.TrimSpace(params.RequestID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "request_id is required", nil)
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	closed, err := terminal.CloseHeadless(params.RequestID, userUUID, isAPIKey)
	if err != nil {
		return nil, headlessTerminalError(err)
	}
	return map[string]any{
		"closed":     closed,
		"request_id": strings.TrimSpace(params.RequestID),
	}, nil
}

func adminTerminalList(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	if req != nil {
		if err := req.BindParams(&params); err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid terminalList parameters", nil)
		}
	}
	userUUID, isAPIKey := callerTerminalIdentity(ctx)
	return map[string]any{
		"sessions": terminal.ListHeadless(userUUID, isAPIKey, params.UUID),
	}, nil
}

func headlessTerminalError(err error) *rpc.JsonRpcError {
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "not found"):
		return rpc.MakeError(rpc.NotFound, msg, nil)
	case strings.Contains(lower, "permission denied"):
		return rpc.MakeError(rpc.PermissionDenied, msg, nil)
	case strings.Contains(lower, "offline"), strings.Contains(lower, "not currently connected"):
		return rpc.MakeError(rpc.Unavailable, msg, nil)
	case strings.Contains(lower, "required"), strings.Contains(lower, "unsupported"), strings.Contains(lower, "positive"):
		return rpc.MakeError(rpc.InvalidParams, msg, nil)
	default:
		return rpc.MakeError(rpc.InternalError, msg, nil)
	}
}
