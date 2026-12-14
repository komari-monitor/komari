package jsonrpc

import (
	"context"
	"encoding/json"

	"github.com/komari-monitor/komari/database"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/oauth"
	oauthfactory "github.com/komari-monitor/komari/web/oauth/factory"
)

// admin.provider.go
// 消息发送器与 OIDC 提供者配置 RPC2 方法（admin 命名空间）。

func init() {
	regMeta("getOidcProvider", adminGetOidc, rpc.MethodMeta{
		Summary: "Get OIDC provider config or templates",
		Params: []rpc.ParamMeta{
			{Name: "provider", Type: "string", Description: "Optional provider name (omit to list all templates)"},
		},
		Returns: "OidcProvider | OidcProvider[]",
	})
	regMeta("setOidcProvider", adminSetOidc, rpc.MethodMeta{
		Summary: "Set OIDC provider config",
		Params: []rpc.ParamMeta{
			{Name: "name", Type: "string", Required: true, Description: "Provider name"},
			{Name: "addition", Type: "string", Required: true, Description: "JSON-encoded provider config string"},
		},
		Returns: "{ message: string }",
	})
}

func adminGetOidc(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Provider string `json:"provider"`
	}
	req.BindParams(&params)
	if params.Provider != "" {
		cfg, err := database.GetOidcConfigByName(params.Provider)
		if err != nil {
			return nil, rpc.MakeError(rpc.NotFound, "Provider not found: "+err.Error(), nil)
		}
		return cfg, nil
	}
	providers := oauthfactory.GetProviderConfigs()
	if len(providers) == 0 {
		return nil, rpc.MakeError(rpc.NotFound, "No OIDC providers found", nil)
	}
	return providers, nil
}

func adminSetOidc(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var oidcConfig models.OidcProvider
	if err := req.BindParams(&oidcConfig); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid configuration: "+err.Error(), nil)
	}
	if oidcConfig.Name == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Provider name is required", nil)
	}
	if _, exists := oauthfactory.GetConstructor(oidcConfig.Name); !exists {
		return nil, rpc.MakeError(rpc.NotFound, "Provider not found: "+oidcConfig.Name, nil)
	}
	if err := database.SaveOidcConfig(&oidcConfig); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to save OIDC provider configuration: "+err.Error(), nil)
	}
	provider, _ := config.GetAs[string](config.OAuthProviderKey, "github")
	if provider == oidcConfig.Name { // 正在使用，重载
		if err := oauth.LoadProvider(oidcConfig.Name, oidcConfig.Addition); err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to load OIDC provider: "+err.Error(), nil)
		}
	}
	actor, ip := auditActor(ctx)
	var fields map[string]any
	if oidcConfig.Addition != "" {
		_ = json.Unmarshal([]byte(oidcConfig.Addition), &fields)
	}
	auditlog.Log(ip, actor, auditlog.JoinLines(
		"Update OIDC provider: provider="+oidcConfig.Name,
		auditlog.FormatMap(fields)...,
	), "warn")
	return map[string]any{"message": "OIDC provider set successfully"}, nil
}
