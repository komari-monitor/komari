package mcp

import (
	"fmt"
	"strings"

	"github.com/komari-monitor/komari/pkg/rpc"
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
		Description: "Diagnose a node using available monitoring and diagnostic tools",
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

func promptAvailable(p *rpc.Principal, name string) bool {
	switch name {
	case "large-file-transfer":
		return rpc.CheckPrincipal(p, "admin:fileCreateTransferToken")
	case "interactive-shell":
		return rpc.CheckPrincipal(p, "admin:terminalOpen")
	case "node-diagnostics":
		return rpc.CheckPrincipal(p, "common:getNodesLatestStatus")
	}
	return false
}

func listPrompts(p *rpc.Principal) []mcpPrompt {
	prompts := make([]mcpPrompt, 0, len(builtinPrompts))
	for _, prompt := range builtinPrompts {
		if promptAvailable(p, prompt.Name) {
			prompts = append(prompts, prompt)
		}
	}
	return prompts
}

func getPrompt(p *rpc.Principal, name string, args map[string]string) (map[string]any, bool) {
	name = strings.TrimSpace(name)
	if !promptAvailable(p, name) {
		return nil, false
	}
	uuidHint := strings.TrimSpace(args["uuid"])
	if uuidHint == "" {
		uuidHint = "<client_uuid>"
	}
	pathHint := strings.TrimSpace(args["path"])
	if pathHint == "" {
		pathHint = "/path/to/file"
	}

	switch name {
	case "node-diagnostics":
		text := fmt.Sprintf("Diagnose node %q. Use list_nodes to identify nodes and get_status for live status. Check list_metrics, then query_metrics with entity_id set to the node UUID.", uuidHint)
		if rpc.CheckPrincipal(p, "admin:getLogs") {
			text += "\nCheck get_logs for relevant audit events."
		}
		if rpc.CheckPrincipal(p, "admin:exec") {
			text += "\nUse exec for read-only shell diagnostics. Commands and results are logged."
		}
		if rpc.CheckPrincipal(p, "admin:fileRead") {
			text += "\nUse read_file with offset=-4096 to inspect the end of a log file."
		}
		return singleUserPromptResult(builtinPrompts[0].Description, text), true

	case "large-file-transfer":
		action := strings.ToLower(strings.TrimSpace(args["action"]))
		if action != "upload" {
			action = "download"
		}
		text := fmt.Sprintf(
			"Use read_file for reads up to 1 MiB per call and write_file for writes up to 4 MiB. Use encoding=base64 for binary content.\n"+
				"For larger files call transfer_file(uuid=%q, path=%q, action=%q, ttl_seconds=1800). Keep the returned URL private.\n"+
				"For upload follow guide.chunked: POST url+'&operation=init' -> POST url+'&operation=chunk&upload_id=...&chunk_index=...' -> POST url+'&operation=merge' (or single-request PUT url).\n"+
				"For download use GET url (supports Range and HEAD).",
			uuidHint, pathHint, action,
		)
		return singleUserPromptResult(builtinPrompts[1].Description, text), true

	case "interactive-shell":
		text := fmt.Sprintf(
			"Open a persistent shell with terminal(action=\"open\", uuid=%q, keepalive_seconds=1800).\n"+
				"Use the returned request_id with terminal(action=\"input\", request_id=..., input=\"...\", append_newline=true, wait_ms=2000). Use ctrl for control keys.\n"+
				"Poll output with terminal(action=\"read\", request_id=..., wait_ms=2000).\n"+
				"Finish with terminal(action=\"close\", request_id=...).",
			uuidHint,
		)
		return singleUserPromptResult(builtinPrompts[2].Description, text), true
	}
	return nil, false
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
