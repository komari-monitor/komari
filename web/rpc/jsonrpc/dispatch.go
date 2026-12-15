package jsonrpc

import (
	"context"

	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
)

// privateSiteLoginWhitelist 私有站点模式下仍允许匿名访问的方法白名单。
// 这些方法返回登录页渲染所需的元信息(站点配置、版本、当前登录态占位)。
// 不在此白名单的 public:* 方法(如 getNodesInformation)会被私有站点拦截。
var privateSiteLoginWhitelist = map[string]bool{
	"public:getMe":              true,
	"public:getPublicSettings":  true,
	"public:getVersion":         true,
}

// Dispatch 是所有传输入口的统一分发点：私有站点检查 → 权限校验 → 执行方法。
// ctx 携带可选的取消/超时；meta 为调用者身份元数据（Principal 为权威来源）。
// 始终返回完整的 JsonRpcResponse（包含错误）。
func Dispatch(ctx context.Context, meta *rpc.ContextMeta, req *rpc.JsonRpcRequest) *rpc.JsonRpcResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	if meta == nil {
		meta = &rpc.ContextMeta{Principal: rpc.NewAnonymousPrincipal()}
	}
	// 保证 Principal 与 Permission 字段双向同步(后者用于向后兼容)。
	if meta.Principal == nil {
		if meta.Permission != "" {
			meta.Principal = rpc.PrincipalFromRole(meta.Permission)
		} else {
			meta.Principal = rpc.NewAnonymousPrincipal()
		}
	}
	if meta.Permission == "" {
		meta.Permission = meta.Principal.PrimaryRole()
	}

	// 私有站点：未认证访客一律拒绝，但放行登录页所需的元信息接口(见 issue #567)。
	// 持有有效临时分享许可(temp_key)的匿名访客同样放行，使「临时分析」分享链接在私有站点下可用；
	// 后续 CheckPrincipal 仍会将匿名主体限制在 public:*(guest 角色)范围内，admin 方法不受影响。
	if meta.Principal.Type == rpc.PrincipalAnonymous && !privateSiteLoginWhitelist[req.Method] && !meta.TempShareValid {
		if privateSite, _ := config.GetAs[bool](config.PrivateSiteKey); privateSite {
			return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, "Private site enabled, please login first", nil)
		}
	}

	// 命名空间权限校验:基于 Principal 的能力集(集合成员语义)。
	if !rpc.CheckPrincipal(meta.Principal, req.Method) {
		if meta.Principal != nil && meta.Principal.IsAPIKey && rpc.IsUserSessionOnly(req.Method) {
			return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, "Permission denied: this operation requires an interactive user session", nil)
		}
		if meta.Principal != nil && meta.Principal.IsAPIKey && rpc.RequiredRole(req.Method) == rpc.RoleAdmin {
			return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, "Permission denied: API key lacks required scope ("+rpc.RequiredScope(req.Method)+")", nil)
		}
		return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, "Permission denied", nil)
	}

	resp := rpc.CallWithContext(rpc.NewContextWithMeta(ctx, meta), req.ID, req.Method, req.Params)
	if meta.Principal != nil && meta.Principal.DataMasking && resp != nil {
		if resp.Error == nil {
			resp.Result = redactMaskedResult(req.Method, resp.Result)
		} else if resp.Error.Message != "" {
			resp.Error.Message = redactFreeformText(resp.Error.Message)
		}
	}
	return resp
}

// OnInternalRequest 内部调用 RPC 方法（如服务端代码代发请求），仅携带权限分组。
// group: 调用者权限分组 (guest/client/admin)；method: "namespace:method"；params: 参数。
func OnInternalRequest(ctx context.Context, group string, method string, params interface{}) *rpc.JsonRpcResponse {
	meta := &rpc.ContextMeta{Permission: group}
	req := &rpc.JsonRpcRequest{Version: rpc.RPC_VERSION, Method: method, Params: params}
	return Dispatch(ctx, meta, req)
}
