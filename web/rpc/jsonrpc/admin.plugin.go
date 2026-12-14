package jsonrpc

import (
	"context"
	"errors"
	"strings"

	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/internal/plugin"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func init() {
	RegisterWithGroupAndMeta("listPlugins", rpc.RoleAdmin, adminListPlugins, &rpc.MethodMeta{
		Name:    "admin:listPlugins",
		Summary: "List installed plugins with enabled/running state",
		Returns: "Plugin[]",
	})
	RegisterWithGroupAndMeta("setPluginEnabled", rpc.RoleAdmin, adminSetPluginEnabled, &rpc.MethodMeta{
		Name:    "admin:setPluginEnabled",
		Summary: "Enable or disable a plugin by short name",
		Params: []rpc.ParamMeta{
			{Name: "short", Type: "string", Required: true, Description: "Plugin short name"},
			{Name: "enabled", Type: "boolean", Required: true, Description: "Desired enabled state"},
			{Name: "approved", Type: "boolean", Description: "Approve changed plugin permissions when enabling"},
		},
		Returns: "null | { requires_approval: true }",
	})
	RegisterWithGroupAndMeta("getPluginLogs", rpc.RoleAdmin, adminGetPluginLogs, &rpc.MethodMeta{
		Name:    "admin:getPluginLogs",
		Summary: "Get the bounded runtime log buffer of a plugin",
		Params: []rpc.ParamMeta{
			{Name: "short", Type: "string", Required: true, Description: "Plugin short name"},
		},
		Returns: "{ logs: string }",
	})
	RegisterWithGroupAndMeta("deletePlugin", rpc.RoleAdmin, adminDeletePlugin, &rpc.MethodMeta{
		Name:    "admin:deletePlugin",
		Summary: "Delete an installed plugin and its persisted state",
		Params: []rpc.ParamMeta{
			{Name: "short", Type: "string", Required: true, Description: "Plugin short name"},
		},
		Returns: "null",
	})
	RegisterWithGroupAndMeta("getPluginConfiguration", rpc.RoleAdmin, adminGetPluginConfiguration, &rpc.MethodMeta{
		Name:    "admin:getPluginConfiguration",
		Summary: "Get a plugin's declared config items and saved values",
		Params: []rpc.ParamMeta{
			{Name: "short", Type: "string", Required: true, Description: "Plugin short name"},
		},
		Returns: "{ configuration: object, data: object }",
	})
	RegisterWithGroupAndMeta("setPluginConfiguration", rpc.RoleAdmin, adminSetPluginConfiguration, &rpc.MethodMeta{
		Name:    "admin:setPluginConfiguration",
		Summary: "Save a plugin's configuration values",
		Params: []rpc.ParamMeta{
			{Name: "short", Type: "string", Required: true, Description: "Plugin short name"},
			{Name: "data", Type: "object", Description: "Configuration key-value map"},
		},
		Returns: "null",
	})
}

func adminListPlugins(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	return plugin.List(), nil
}

// adminSetPluginEnabled is the single switch entry point. When a plugin's
// declared permissions differ from the approved hash, enabling it returns
// { requires_approval: true } instead of an error; the caller then shows a
// permission dialog and retries with approved=true.
func adminSetPluginEnabled(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	short, ok := rpc.GetParamAs[string](req, "short")
	if !ok || strings.TrimSpace(short) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "short is required", nil)
	}
	enabled, _ := rpc.GetParamAs[bool](req, "enabled")
	approved, _ := rpc.GetParamAs[bool](req, "approved")
	if err := plugin.SetEnabled(short, enabled, approved); err != nil {
		if errors.Is(err, plugin.ErrPermissionApprovalRequired) {
			return map[string]any{"requires_approval": true}, nil
		}
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	action := "Disable plugin"
	if enabled {
		action = "Enable plugin"
	}
	msg := action + ": " + short
	if enabled && approved {
		msg += " (permissions approved)"
	}
	auditlog.Log(ip, actor, msg, "warn")
	return nil, nil
}

func adminGetPluginLogs(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	short, ok := rpc.GetParamAs[string](req, "short")
	if !ok || strings.TrimSpace(short) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "short is required", nil)
	}
	return map[string]any{"logs": plugin.GetLogs(short)}, nil
}

func adminDeletePlugin(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	short, ok := rpc.GetParamAs[string](req, "short")
	if !ok || strings.TrimSpace(short) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "short is required", nil)
	}
	if err := plugin.Delete(short); err != nil {
		if errors.Is(err, plugin.ErrNotInstalled) {
			return nil, rpc.MakeError(rpc.NotFound, err.Error(), nil)
		}
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, "Delete plugin: "+short, "warn")
	return nil, nil
}

func adminGetPluginConfiguration(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	short, ok := rpc.GetParamAs[string](req, "short")
	if !ok || strings.TrimSpace(short) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "short is required", nil)
	}
	info, err := plugin.Manifest(short)
	if err != nil {
		return nil, rpc.MakeError(rpc.NotFound, err.Error(), nil)
	}
	values, err := plugin.GetConfiguration(short)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return map[string]any{"configuration": info.Configuration, "data": values}, nil
}

func adminSetPluginConfiguration(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	short, ok := rpc.GetParamAs[string](req, "short")
	if !ok || strings.TrimSpace(short) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "short is required", nil)
	}
	data, _ := rpc.GetParamAs[map[string]any](req, "data")
	if err := plugin.SaveConfiguration(short, data); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	if err := plugin.Reload(short); err != nil {
		auditlog.Log(ip, actor, auditlog.JoinLines(
			"Update plugin configuration (reload failed): plugin="+short,
			append(auditlog.FormatMap(data), "Reload error: "+err.Error())...,
		), "error")
		return nil, rpc.MakeError(rpc.InternalError, "plugin configuration saved but reload failed: "+err.Error(), nil)
	}
	auditlog.Log(ip, actor, auditlog.JoinLines(
		"Update plugin configuration: plugin="+short,
		auditlog.FormatMap(data)...,
	), "info")
	return nil, nil
}
