package jsonrpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/filemanager"
)

func init() {
	regMeta("fileList", adminFileList, rpc.MethodMeta{
		Summary: "List a directory on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Directory path on the remote host"},
		},
		Returns: "{ path, entries: FileEntry[] }",
	})
	regMeta("fileListRoots", adminFileListRoots, rpc.MethodMeta{
		Summary: "List filesystem roots exposed by an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
		},
		Returns: "{ roots: string[] }",
	})
	regMeta("fileStat", adminFileStat, rpc.MethodMeta{
		Summary: "Read file metadata from an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote file or directory path"},
		},
		Returns: "FileEntry",
	})
	regMeta("fileRead", adminFileRead, rpc.MethodMeta{
		Summary:     "Read bounded text or binary file contents from an agent",
		Description: "Reads up to limit bytes (default 64 KiB, max 1 MiB) from offset (use negative offset such as -4096 to tail from EOF). For large files, use admin:fileCreateTransferToken.",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote file path"},
			{Name: "offset", Type: "integer", Description: "Byte offset (default 0; negative reads relative to EOF)"},
			{Name: "limit", Type: "integer", Description: "Maximum bytes to read (default 65536, max 1048576)"},
			{Name: "encoding", Type: "string", Description: "Output encoding: utf8 (default) or base64"},
		},
		Returns: "{ path, offset, bytes_read, total_size, eof, encoding, utf8_valid?, content }",
	})
	regMeta("fileWrite", adminFileWrite, rpc.MethodMeta{
		Summary:     "Write or overwrite a small file (up to 4 MiB) on an agent",
		Description: "Writes UTF-8 text or base64-decoded bytes up to 4 MiB to path on an agent. For larger files, use admin:fileCreateTransferToken with action=upload.",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote target file path"},
			{Name: "content", Type: "string", Required: true, Description: "File contents (empty string creates an empty file)"},
			{Name: "encoding", Type: "string", Description: "Input encoding: utf8 (default) or base64"},
		},
		Returns: "{ path, bytes_written, encoding }",
	})
	regMeta("fileCreateTransferToken", adminFileCreateTransferToken, rpc.MethodMeta{
		Summary:     "Create a temporary HTTP upload or download token URL for large files",
		Description: "Issues a scoped preview_token (default 1800s / 30m, customizable via ttl_seconds) and returns HTTP endpoints plus chunked (preferred) and direct transfer instructions.",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote file path bound to the token"},
			{Name: "action", Type: "string", Description: "Token action: download (default) or upload"},
			{Name: "ttl_seconds", Type: "integer", Description: "Token lifetime in seconds (default 1800, range 10..86400)"},
		},
		Returns: "{ token, action, uuid, path, expires_in, expires_at, url, relative_url, max_upload_bytes, recommended_chunk_size, guide }",
	})
	regMeta("fileMkdir", adminFileMkdir, rpc.MethodMeta{
		Summary: "Create a directory on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Directory path to create"},
			{Name: "mode", Type: "string", Description: "Optional Unix permission mode (e.g. '0755')"},
		},
	})
	regMeta("fileDelete", adminFileDelete, rpc.MethodMeta{
		Summary: "Delete a file or directory on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote path to delete"},
		},
	})
	regMeta("fileMove", adminFileMove, rpc.MethodMeta{
		Summary: "Move or rename a path on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "source", Type: "string", Required: true, Description: "Source path"},
			{Name: "destination", Type: "string", Required: true, Description: "Destination path"},
		},
	})
	regMeta("fileCopy", adminFileCopy, rpc.MethodMeta{
		Summary: "Copy a file on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "source", Type: "string", Required: true, Description: "Source path"},
			{Name: "destination", Type: "string", Required: true, Description: "Destination path"},
		},
	})
	regMeta("fileChmod", adminFileChmod, rpc.MethodMeta{
		Summary: "Change file permissions on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote path"},
			{Name: "mode", Type: "string", Required: true, Description: "Octal permission mode (e.g. '0644')"},
		},
	})
	regMeta("fileChown", adminFileChown, rpc.MethodMeta{
		Summary: "Change file ownership on a Unix agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Remote path"},
			{Name: "uid", Type: "integer", Description: "Numeric user ID"},
			{Name: "gid", Type: "integer", Description: "Numeric group ID"},
			{Name: "owner", Type: "string", Description: "User name"},
			{Name: "group", Type: "string", Description: "Group name"},
		},
	})
	regMeta("fileSearch", adminFileSearch, rpc.MethodMeta{
		Summary: "Search paths or file contents on an agent",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "path", Type: "string", Required: true, Description: "Root path to search under"},
			{Name: "query", Type: "string", Required: true, Description: "Filename or text query"},
			{Name: "content", Type: "boolean", Description: "Search inside file contents when true"},
		},
	})
}

type filePathParams struct {
	UUID string `json:"uuid"`
	Path string `json:"path"`
}

func adminFileListRoots(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params filePathParams
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	return callAgentFile(ctx, params.UUID, "list_roots", map[string]any{"path": ""}, "", false)
}

func adminFileList(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params filePathParams
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	return callAgentFile(ctx, params.UUID, "list", map[string]any{"path": params.Path}, "", false)
}

func adminFileStat(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params filePathParams
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	return callAgentFile(ctx, params.UUID, "stat", map[string]any{"path": params.Path}, params.Path, false)
}

func adminFileMkdir(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Mode string `json:"mode"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	return callAgentFile(ctx, params.UUID, "mkdir", map[string]any{"path": params.Path, "mode": params.Mode}, params.Path, true)
}

func adminFileDelete(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params filePathParams
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	return callAgentFile(ctx, params.UUID, "delete", map[string]any{"path": params.Path}, params.Path, true)
}

func adminFileMove(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID        string `json:"uuid"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if strings.TrimSpace(params.Source) == "" || strings.TrimSpace(params.Destination) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "source and destination are required", nil)
	}
	return callAgentFile(ctx, params.UUID, "move", map[string]any{
		"source": params.Source, "destination": params.Destination,
	}, params.Source+" -> "+params.Destination, true)
}

func adminFileCopy(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID        string `json:"uuid"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if strings.TrimSpace(params.Source) == "" || strings.TrimSpace(params.Destination) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "source and destination are required", nil)
	}
	return callAgentFile(ctx, params.UUID, "copy", map[string]any{
		"source": params.Source, "destination": params.Destination,
	}, params.Source+" -> "+params.Destination, true)
}
func adminFileChmod(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Mode string `json:"mode"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.Mode) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "mode is required", nil)
	}
	return callAgentFile(ctx, params.UUID, "chmod", map[string]any{"path": params.Path, "mode": params.Mode}, params.Path, true)
}

func adminFileChown(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		UID   *int   `json:"uid"`
		GID   *int   `json:"gid"`
		Owner string `json:"owner"`
		Group string `json:"group"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	if params.UID == nil && params.GID == nil &&
		strings.TrimSpace(params.Owner) == "" && strings.TrimSpace(params.Group) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uid, gid, owner or group is required", nil)
	}
	args := map[string]any{"path": params.Path}
	if params.UID != nil {
		args["uid"] = *params.UID
	}
	if params.GID != nil {
		args["gid"] = *params.GID
	}
	if params.Owner != "" {
		args["owner"] = params.Owner
	}
	if params.Group != "" {
		args["group"] = params.Group
	}
	return callAgentFile(ctx, params.UUID, "chown", args, params.Path, true)
}

func adminFileSearch(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Query   string `json:"query"`
		Content bool   `json:"content"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.Query) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "query is required", nil)
	}
	return callAgentFileWithOptions(ctx, params.UUID, "search", map[string]any{
		"path": params.Path, "query": params.Query, "content": params.Content,
	}, params.Path, false, filemanager.CallOptions{Timeout: 90 * time.Second})
}

func callAgentFile(ctx context.Context, uuid, operation string, args map[string]any, auditPath string, mutating bool) (any, *rpc.JsonRpcError) {
	return callAgentFileWithOptions(ctx, uuid, operation, args, auditPath, mutating, filemanager.CallOptions{})
}

func callAgentFileWithOptions(ctx context.Context, uuid, operation string, args map[string]any, auditPath string, mutating bool, options filemanager.CallOptions) (any, *rpc.JsonRpcError) {
	if strings.TrimSpace(uuid) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	client, err := clients.GetClientByUUID(uuid)
	if err != nil {
		return nil, rpc.MakeError(rpc.NotFound, "client not found", nil)
	}
	raw, err := filemanager.Call(ctx, uuid, operation, args, options)
	if err != nil {
		return nil, fileOperationError(err)
	}
	var result any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "invalid file response from agent", nil)
		}
	}
	if mutating {
		actor, ip := auditActor(ctx)
		clientLabel := auditlog.FormatClient(client.Name, uuid)
		parts := []string{
			fmt.Sprintf("File %s: client=%s", operation, clientLabel),
		}
		if auditPath != "" {
			parts = append(parts, "path="+auditPath)
		}
		if mode, ok := args["mode"].(string); ok && strings.TrimSpace(mode) != "" {
			parts = append(parts, "mode="+strings.TrimSpace(mode))
		}
		if owner, ok := args["owner"].(string); ok && strings.TrimSpace(owner) != "" {
			parts = append(parts, "owner="+strings.TrimSpace(owner))
		}
		if group, ok := args["group"].(string); ok && strings.TrimSpace(group) != "" {
			parts = append(parts, "group="+strings.TrimSpace(group))
		}
		if uid, ok := args["uid"]; ok {
			parts = append(parts, fmt.Sprintf("uid=%v", uid))
		}
		if gid, ok := args["gid"]; ok {
			parts = append(parts, fmt.Sprintf("gid=%v", gid))
		}
		auditlog.Log(ip, actor, strings.Join(parts, ", "), "warn")
	}
	return result, nil
}

func adminFileRead(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Offset   int64  `json:"offset"`
		Limit    int64  `json:"limit"`
		Encoding string `json:"encoding"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	encoding := strings.ToLower(strings.TrimSpace(params.Encoding))
	if encoding == "" {
		encoding = "utf8"
	}
	if encoding != "utf8" && encoding != "base64" {
		return nil, rpc.MakeError(rpc.InvalidParams, "encoding must be utf8 or base64", nil)
	}
	if _, err := clients.GetClientByUUID(params.UUID); err != nil {
		return nil, rpc.MakeError(rpc.NotFound, "client not found", nil)
	}

	data, resolvedOffset, totalSize, eof, err := filemanager.ReadFileBytes(ctx, params.UUID, params.Path, params.Offset, params.Limit)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "directory") {
			return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
		}
		return nil, fileOperationError(err)
	}

	result := map[string]any{
		"path":       params.Path,
		"offset":     resolvedOffset,
		"bytes_read": len(data),
		"total_size": totalSize,
		"eof":        eof,
		"encoding":   encoding,
	}
	if encoding == "base64" {
		result["content"] = base64.StdEncoding.EncodeToString(data)
	} else {
		validUTF8 := utf8.Valid(data)
		result["utf8_valid"] = validUTF8
		result["content"] = strings.ToValidUTF8(string(data), "\ufffd")
	}
	return result, nil
}

func adminFileWrite(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	encoding := strings.ToLower(strings.TrimSpace(params.Encoding))
	if encoding == "" {
		encoding = "utf8"
	}
	var payload []byte
	switch encoding {
	case "utf8":
		payload = []byte(params.Content)
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(params.Content)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid base64 content: "+err.Error(), nil)
		}
		payload = decoded
	default:
		return nil, rpc.MakeError(rpc.InvalidParams, "encoding must be utf8 or base64", nil)
	}
	if int64(len(payload)) > filemanager.MaxRPCFileWriteBytes {
		return nil, rpc.MakeError(
			rpc.InvalidParams,
			fmt.Sprintf("content size %d exceeds %d bytes limit; use admin:fileCreateTransferToken for large uploads", len(payload), filemanager.MaxRPCFileWriteBytes),
			nil,
		)
	}
	client, err := clients.GetClientByUUID(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.NotFound, "client not found", nil)
	}
	if err := filemanager.WriteFileBytes(ctx, params.UUID, params.Path, payload); err != nil {
		return nil, fileOperationError(err)
	}

	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, fmt.Sprintf("File write: client=%s, path=%s, size=%d", auditlog.FormatClient(client.Name, params.UUID), params.Path, len(payload)), "warn")

	return map[string]any{
		"path":          params.Path,
		"bytes_written": len(payload),
		"encoding":      encoding,
	}, nil
}

func adminFileCreateTransferToken(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		filePathParams
		Action     string `json:"action"`
		TTLSeconds *int   `json:"ttl_seconds"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, invalidFileParams(err)
	}
	if strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if err := requireFilePath(params.Path); err != nil {
		return nil, err
	}
	client, err := clients.GetClientByUUID(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.NotFound, "client not found", nil)
	}

	var ttl time.Duration
	if params.TTLSeconds != nil {
		if *params.TTLSeconds <= 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "ttl_seconds must be positive", nil)
		}
		ttl = time.Duration(*params.TTLSeconds) * time.Second
	}

	actor, ip := auditActor(ctx)
	info, err := filemanager.CreateTransferToken(params.UUID, params.Path, params.Action, ttl, actor)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}

	endpointAction := "download"
	if info.Action == "upload" {
		endpointAction = "upload"
	}
	relativeURL := fmt.Sprintf("/api/preview/client/%s/file/%s?preview_token=%s",
		url.PathEscape(params.UUID),
		endpointAction,
		url.QueryEscape(info.Token),
	)
	fullURL := relativeURL
	if base := resolvePublicBaseURL(ctx); base != "" {
		fullURL = base + relativeURL
	}

	auditlog.Log(ip, actor, fmt.Sprintf("File %s token created: client=%s, path=%s, ttl=%ds", info.Action, auditlog.FormatClient(client.Name, params.UUID), params.Path, info.ExpiresIn), "info")

	return map[string]any{
		"token":                  info.Token,
		"action":                 info.Action,
		"uuid":                   info.ClientUUID,
		"path":                   info.Path,
		"expires_in":             info.ExpiresIn,
		"expires_at":             info.ExpiresAt,
		"url":                    fullURL,
		"relative_url":           relativeURL,
		"max_upload_bytes":       filemanager.MaxUploadSize,
		"recommended_chunk_size": filemanager.DefaultTransferChunkSize,
		"guide":                  buildTransferGuide(info.Action, fullURL),
	}, nil
}

func resolvePublicBaseURL(ctx context.Context) string {
	if meta := rpc.MetaFromContext(ctx); meta != nil {
		if origin := strings.TrimRight(strings.TrimSpace(meta.RequestOrigin), "/"); origin != "" {
			return origin
		}
	}
	domain, err := config.GetAs[string](config.ScriptDomainKey, "")
	if err != nil {
		return ""
	}
	domain = strings.TrimRight(strings.TrimSpace(domain), "/")
	if domain == "" {
		return ""
	}
	if strings.HasPrefix(domain, "http://") || strings.HasPrefix(domain, "https://") {
		return domain
	}
	return "https://" + domain
}

func buildTransferGuide(action, url string) map[string]any {
	if action == "upload" {
		return map[string]any{
			"preferred": "chunked",
			"chunked": map[string]any{
				"summary": "Recommended for large files and strict reverse proxies; uploads in resumable chunks without extra auth headers.",
				"step_1_init": map[string]any{
					"method": "POST",
					"url":    url + "&operation=init",
					"body":   map[string]any{"size": "<total_bytes>", "chunk_size": filemanager.DefaultTransferChunkSize},
				},
				"step_2_chunk": map[string]any{
					"method": "POST",
					"url":    url + "&operation=chunk&upload_id=<upload_id>&chunk_index=<0..N-1>",
					"body":   "<raw binary slice for chunk_index>",
				},
				"step_3_merge": map[string]any{
					"method": "POST",
					"url":    url + "&operation=merge",
					"body":   map[string]any{"upload_id": "<upload_id>"},
				},
				"cancel": map[string]any{
					"method": "POST",
					"url":    url + "&operation=cancel&upload_id=<upload_id>",
				},
			},
			"direct": map[string]any{
				"summary": "Fallback single-request streaming upload (PUT, or POST with &operation=direct).",
				"method":  "PUT",
				"url":     url,
				"body":    "<raw file bytes>",
			},
		}
	}
	return map[string]any{
		"preferred": "direct_or_range",
		"direct": map[string]any{
			"summary": "Download complete file with GET (or inspect headers with HEAD). No additional auth header required.",
			"method":  "GET",
			"url":     url,
		},
		"range_chunked": map[string]any{
			"summary": "Recommended for large files or flaky links: fetch byte slices with the HTTP Range header.",
			"method":  "GET",
			"url":     url,
			"headers": map[string]string{"Range": "bytes=0-1048575"},
		},
	}
}

func invalidFileParams(err error) *rpc.JsonRpcError {
	return rpc.MakeError(rpc.InvalidParams, "invalid request: "+err.Error(), nil)
}

func requireFilePath(path string) *rpc.JsonRpcError {
	if strings.TrimSpace(path) == "" {
		return rpc.MakeError(rpc.InvalidParams, "path is required", nil)
	}
	return nil
}

func fileOperationError(err error) *rpc.JsonRpcError {
	code := rpc.InternalError
	switch {
	case errors.Is(err, filemanager.ErrOffline):
		code = rpc.Unavailable
	case errors.Is(err, filemanager.ErrUnsupported):
		code = rpc.Unimplemented
	case errors.Is(err, filemanager.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		code = rpc.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		code = rpc.Cancelled
	case errors.Is(err, filemanager.ErrUnknownToken):
		code = rpc.NotFound
	default:
		message := strings.ToLower(err.Error())
		switch {
		case strings.Contains(message, "unsupported file operation"):
			code = rpc.Unimplemented
		case strings.Contains(message, "permission denied") || strings.Contains(message, "operation not permitted"):
			code = rpc.PermissionDenied
		case strings.Contains(message, "no such file") || strings.Contains(message, "cannot find") || strings.Contains(message, "not found"):
			code = rpc.NotFound
		}
	}
	return rpc.MakeError(code, err.Error(), nil)
}
