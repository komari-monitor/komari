package mcp

import (
	"fmt"
	"strings"
)

type mcpPromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

type mcpPrompt struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Arguments   []mcpPromptArgument `json:"arguments,omitempty"`
}

var builtinPrompts = []mcpPrompt{
	{
		Name:        "node-diagnostics",
		Description: "Inspect Komari node status, recent metrics, logs, or execute remote diagnostics",
		Arguments: []mcpPromptArgument{
			{Name: "uuid", Description: "Optional target client UUID"},
		},
	},
	{
		Name:        "large-file-transfer",
		Description: "Step-by-step guide for transferring large files cleanly via chunked/direct preview_token URLs",
		Arguments: []mcpPromptArgument{
			{Name: "uuid", Description: "Target client UUID"},
			{Name: "path", Description: "Remote file path"},
			{Name: "action", Description: "upload or download (default download)"},
		},
	},
	{
		Name:        "interactive-shell",
		Description: "Use persistent headless PTY sessions with customizable keepalive duration",
		Arguments: []mcpPromptArgument{
			{Name: "uuid", Description: "Target client UUID"},
		},
	},
}

func listPrompts() []mcpPrompt {
	return builtinPrompts
}

func getPrompt(name string, args map[string]string) (map[string]any, bool) {
	uuidHint := strings.TrimSpace(args["uuid"])
	if uuidHint == "" {
		uuidHint = "<client_uuid>"
	}
	pathHint := strings.TrimSpace(args["path"])
	if pathHint == "" {
		pathHint = "/path/to/file"
	}

	switch strings.TrimSpace(name) {
	case "node-diagnostics":
		text := fmt.Sprintf(
			"Diagnose node %s:\n"+
				"1. Call common_getNodes and common_getNodesLatestStatus (with uuid=%q if inspecting one node).\n"+
				"2. Check recent time-series via common_getRecords or public_queryMetrics.\n"+
				"3. If exec_run is granted, run read-only diagnostics with admin_exec (wait_seconds defaults to 20s in MCP, e.g. command=\"uname -a; uptime; df -h; free -m\").\n"+
				"4. If terminal_access is granted, inspect config/log files with admin_fileStat and admin_fileRead (supports negative offset from EOF, e.g. offset=-4096).",
			uuidHint, uuidHint,
		)
		return singleUserPromptResult(builtinPrompts[0].Description, text), true

	case "large-file-transfer":
		action := strings.ToLower(strings.TrimSpace(args["action"]))
		if action != "upload" {
			action = "download"
		}
		text := fmt.Sprintf(
			"Transferring %q on client %s (action=%s):\n"+
				"1. For small UTF-8/binary payloads <= 4 MiB, prefer admin_fileRead / admin_fileWrite directly.\n"+
				"2. For larger files, call admin_fileCreateTransferToken(uuid=%q, path=%q, action=%q, ttl_seconds=1800).\n"+
				"   - The token defaults to 30 minutes (1800s) and can be customized between 10 and 86400 seconds.\n"+
				"3. For upload (preferred chunked workflow returned in guide.chunked): POST url+'&operation=init' -> POST url+'&operation=chunk&upload_id=...&chunk_index=...' -> POST url+'&operation=merge' (or fallback single-request PUT url).\n"+
				"4. For download: GET url (supports Range: bytes=start-end and HEAD url).",
			pathHint, uuidHint, action, uuidHint, pathHint, action,
		)
		return singleUserPromptResult(builtinPrompts[1].Description, text), true

	case "interactive-shell":
		text := fmt.Sprintf(
			"Interactive PTY session on client %s:\n"+
				"1. Call admin_terminalOpen(uuid=%q, keepalive_seconds=1800) to open a persistent interactive shell (default keepalive: 30 minutes, customizable 10..86400s).\n"+
				"2. Run commands or interact with TUIs via admin_terminalInput(request_id=..., input=\"...\", append_newline=true, wait_ms=2000). Use ctrl=\"c\" / \"d\" / \"z\" to send control keys.\n"+
				"3. Poll additional output with admin_terminalRead(request_id=..., wait_ms=2000). Reads and inputs automatically extend the keepalive timer.\n"+
				"4. Close explicitly with admin_terminalClose(request_id=...) when done.",
			uuidHint, uuidHint,
		)
		return singleUserPromptResult(builtinPrompts[2].Description, text), true

	default:
		return nil, false
	}
}

func singleUserPromptResult(description, text string) map[string]any {
	return map[string]any{
		"description": description,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": map[string]any{
					"type": "text",
					"text": text,
				},
			},
		},
	}
}
