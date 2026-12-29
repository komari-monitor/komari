package jsonrpc

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
)

// OnRpcRequest 是 /api/rpc2 的统一入口：GET 升级为 WebSocket，POST 处理单条/批量 JSON-RPC。
func OnRpcRequest(c *gin.Context) {
	// GET -> WebSocket
	if c.Request.Method == http.MethodGet {
		serveWebSocket(c)
		return
	}

	if c.Request.Method != http.MethodPost {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return
	}
	servePost(c)
}

// CallFromGin 供传统 gin handler / 路由桥转调 RPC 方法。
// 复用 IdentityMiddleware 已识别的 principal；未识别时兜底调用 IdentifyPrincipal。
func CallFromGin(c *gin.Context, method string, params any) *rpc.JsonRpcResponse {
	meta := buildContextMeta(c)
	req := &rpc.JsonRpcRequest{Version: rpc.RPC_VERSION, Method: method, Params: params}
	return dispatchWithSensitive(c.Request.Context(), c, meta, req)
}

// dispatchWithSensitive 在统一分发前对敏感方法补充二次验证，使各调用入口行为一致。
// 对已通过命名空间权限校验的敏感方法，要求调用方满足敏感操作 2FA。
// 校验基于 Principal(API Key 放行、未配置 2FA 的账号放行),Dispatch 仍为权威鉴权点。
//
// 2FA code 按"每请求"提取:优先取自本条 RPC 请求的 params(2fa_code/two_factor_code/otp),
// 这对 WebSocket 长连接尤其重要——每条敏感消息携带新鲜的 TOTP 码,避免连接级握手码过期或被复用;
// 缺失时回退到 X-2FA-Code / X-Two-Factor-Code 请求头与 query(REST/直连场景)。
//
// 若请求已被 RequireSensitive2FA 中间件校验过(sensitive_2fa_verified),则跳过,避免重复校验。
func dispatchWithSensitive(ctx context.Context, c *gin.Context, meta *rpc.ContextMeta, req *rpc.JsonRpcRequest) *rpc.JsonRpcResponse {
	if meta != nil && meta.Principal != nil && (c == nil || !c.GetBool("sensitive_2fa_verified")) &&
		rpc.IsSensitive(req.Method) && rpc.CheckPrincipal(meta.Principal, req.Method) {
		code := extractRequestTwoFACode(req)
		if code == "" && c != nil {
			code = headerOrQueryTwoFACode(c)
		}
		if code != "" || meta.Principal.IsAPIKey || meta.SessionToken == "" {
			if err := api.VerifySensitive2FACore(meta.Principal.UserUUID, code, meta.Principal.IsAPIKey); err != nil {
				return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, err.Error(), nil)
			}
			if code != "" && !meta.Principal.IsAPIKey && meta.SessionToken != "" {
				accounts.GrantStepUp(meta.SessionToken, meta.Principal.UserUUID, meta.RemoteIP)
			}
		} else if _, ok := accounts.GetStepUpExpiry(meta.SessionToken, meta.Principal.UserUUID, meta.RemoteIP); !ok {
			if err := api.VerifySensitive2FACore(meta.Principal.UserUUID, "", false); err != nil {
				return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, err.Error(), nil)
			}
		}
	}
	return Dispatch(ctx, meta, req)
}

// extractRequestTwoFACode 从单条 RPC 请求的命名参数中提取 2FA code。
// 仅支持对象(map)形式的 params;按 2fa_code / two_factor_code / otp 顺序查找。
func extractRequestTwoFACode(req *rpc.JsonRpcRequest) string {
	for _, key := range []string{"2fa_code", "two_factor_code", "otp"} {
		if v, ok := rpc.GetParamAs[string](req, key); ok && v != "" {
			return v
		}
	}
	return ""
}

// headerOrQueryTwoFACode 从请求头 / query 兜底提取 2FA code(不读取 body,避免消费请求体)。
func headerOrQueryTwoFACode(c *gin.Context) string {
	if code := c.GetHeader("X-2FA-Code"); code != "" {
		return code
	}
	if code := c.GetHeader("X-Two-Factor-Code"); code != "" {
		return code
	}
	for _, key := range []string{"2fa_code", "two_factor_code", "otp"} {
		if code := c.Query(key); code != "" {
			return code
		}
	}
	return ""
}

const (
	// maxRPCRequestBodyBytes caps authenticated HTTP POST /api/rpc2 and bridged
	// JSON-RPC bodies (sized to fit max 4 MiB base64 admin:fileWrite payloads).
	maxRPCRequestBodyBytes int64 = 8 << 20 // 8 MiB
	// maxAnonymousRPCRequestBodyBytes caps unauthenticated public /api/rpc2 HTTP bodies.
	maxAnonymousRPCRequestBodyBytes int64 = 64 << 10 // 64 KiB
	// maxRPCWSFrameBytes caps authenticated /api/rpc2 WebSocket frames.
	maxRPCWSFrameBytes int64 = 8 << 20 // 8 MiB
	// maxAnonymousRPCWSFrameBytes caps unauthenticated public /api/rpc2 WebSocket frames.
	maxAnonymousRPCWSFrameBytes int64 = 64 << 10 // 64 KiB
)

func serveWebSocket(c *gin.Context) {
	conn, err := api.UpgradeSafeConn(c, api.EnableWebSocketCompression)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Failed to upgrade to WebSocket." + err.Error()})
		return
	}
	defer conn.Close()

	meta := buildContextMeta(c)
	if meta == nil || meta.Principal == nil || meta.Principal.Type == rpc.PrincipalAnonymous {
		conn.SetReadLimit(maxAnonymousRPCWSFrameBytes)
	} else {
		conn.SetReadLimit(maxRPCWSFrameBytes)
	}
	for {
		var req rpc.JsonRpcRequest
		if err := conn.ReadJSON(&req); err != nil {
			var se *json.SyntaxError
			var ute *json.UnmarshalTypeError
			if errors.As(err, &se) || errors.As(err, &ute) {
				conn.WriteJSON(rpc.ErrorResponse(nil, rpc.InvalidRequest, "bad request: "+err.Error(), nil))
				continue
			}
			// 其它视为连接/IO 错误，结束循环
			break
		}
		if jerr := req.Validate(); jerr != nil {
			conn.WriteJSON(jerr.ResponseWithID(req.ID))
			continue
		}
		// 同步写：SafeConn 内部有锁，串行写避免响应乱序与并发竞态。
		conn.WriteJSON(dispatchWithSensitive(context.Background(), c, meta, &req))
	}
}

func servePost(c *gin.Context) {
	meta := buildContextMeta(c)
	maxBodyBytes := maxRPCRequestBodyBytes
	if meta == nil || meta.Principal == nil || meta.Principal.Type == rpc.PrincipalAnonymous {
		maxBodyBytes = maxAnonymousRPCRequestBodyBytes
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.JSON(http.StatusRequestEntityTooLarge, rpc.ErrorResponse(nil, rpc.InvalidRequest, "request body too large", nil))
			return
		}
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "read body error", err.Error()))
		return
	}
	requests, jerr := rpc.ParseRequests(body)
	if jerr != nil {
		c.JSON(http.StatusBadRequest, jerr.Response())
		return
	}

	responses := make([]*rpc.JsonRpcResponse, 0, len(requests))
	for _, rreq := range requests {
		responses = append(responses, dispatchWithSensitive(c.Request.Context(), c, meta, rreq))
	}
	// 单条直接对象，批量数组（符合 JSON-RPC 2.0）。
	if len(responses) == 1 {
		c.JSON(http.StatusOK, responses[0])
	} else {
		c.JSON(http.StatusOK, responses)
	}
}

// BuildContextMeta constructs an *rpc.ContextMeta from a Gin request context.
func BuildContextMeta(c *gin.Context) *rpc.ContextMeta {
	return buildContextMeta(c)
}

// RequestOriginFromGin derives the external scheme://host origin from a Gin request,
// respecting X-Forwarded-Host, X-Forwarded-Proto, X-Forwarded-Scheme, CF-Visitor, and Forwarded headers.
func RequestOriginFromGin(c *gin.Context) string {
	return requestOriginFromGin(c)
}

func requestOriginFromGin(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if idx := strings.Index(host, ","); idx >= 0 {
		host = strings.TrimSpace(host[:idx])
	}
	if host == "" {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return ""
	}
	scheme := extractForwardedScheme(c.Request)
	if scheme != "http" && scheme != "https" {
		if c.Request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + host
}

func extractForwardedScheme(r *http.Request) string {
	if s := normalizeScheme(firstHeaderValue(r.Header.Get("X-Forwarded-Proto"))); s != "" {
		return s
	}
	if s := normalizeScheme(firstHeaderValue(r.Header.Get("X-Forwarded-Scheme"))); s != "" {
		return s
	}
	if cfVisitor := strings.TrimSpace(r.Header.Get("CF-Visitor")); cfVisitor != "" {
		var parsed struct {
			Scheme string `json:"scheme"`
		}
		if err := json.Unmarshal([]byte(cfVisitor), &parsed); err == nil {
			if s := normalizeScheme(parsed.Scheme); s != "" {
				return s
			}
		}
	}
	if forwarded := firstHeaderValue(r.Header.Get("Forwarded")); forwarded != "" {
		for _, part := range strings.Split(forwarded, ";") {
			part = strings.TrimSpace(part)
			if len(part) >= 6 && strings.EqualFold(part[:6], "proto=") {
				val := strings.Trim(strings.TrimSpace(part[6:]), `"`)
				if s := normalizeScheme(val); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func firstHeaderValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if idx := strings.Index(raw, ","); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return raw
}

func normalizeScheme(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "http" || s == "https" {
		return s
	}
	return ""
}

// buildContextMeta 从 gin.Context 构建 *rpc.ContextMeta。
// 复用 IdentityMiddleware 已识别的 principal(api.GetPrincipal)；若未识别则兜底调用
// api.IdentifyPrincipal。填充 principal、Permission(兼容)、User、各 UUID、token 等字段。
func buildContextMeta(c *gin.Context) *rpc.ContextMeta {
	// 优先读取中间件已识别的 principal；未识别时兜底自行识别(如 /api/rpc2 请求)。
	p := api.GetPrincipal(c)
	if p == nil {
		p = api.IdentifyPrincipal(c)
	}

	meta := &rpc.ContextMeta{
		Principal:     p,
		Permission:    p.PrimaryRole(), // 兼容现有 handler 与 Dispatch
		RemoteIP:      c.ClientIP(),
		UserAgent:     c.GetHeader("User-Agent"),
		RequestOrigin: requestOriginFromGin(c),
	}

	// 根据主体类型填充具体字段。
	switch p.Type {
	case rpc.PrincipalUser:
		meta.UserUUID = p.UserUUID
		if session, err := c.Cookie("session_token"); err == nil && session != "" {
			meta.SessionToken = session
			if user, err := accounts.GetUserBySession(session); err == nil {
				meta.User = &user
			}
		}
	case rpc.PrincipalAgent:
		meta.ClientUUID = p.ClientUUID
		// 尝试提取 client token(用于某些 handler 需要原始 token 的场景)。
		// 优先查询参数 ?Authorization=<token>，再尝试 Bearer header。
		if token := c.Query("Authorization"); token != "" {
			meta.ClientToken = token
		} else if auth := c.GetHeader("Authorization"); auth != "" && len(auth) > len("Bearer ") {
			meta.ClientToken = auth[len("Bearer "):]
		}
	}

	// 临时分享访问许可。
	meta.TempShareValid = hasTempShareAccess(c)
	return meta
}

// hasTempShareAccess 校验 temp_key cookie 是否为有效的临时分享访问许可。
func hasTempShareAccess(c *gin.Context) bool {
	tempKey, err := c.Cookie("temp_key")
	if err != nil || tempKey == "" {
		return false
	}
	expireAt, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	if err != nil {
		return false
	}
	allowKey, err := config.GetAs[string]("tempory_share_token", "")
	if err != nil || allowKey == "" || len(tempKey) != len(allowKey) || subtle.ConstantTimeCompare([]byte(tempKey), []byte(allowKey)) != 1 {
		return false
	}
	return expireAt >= time.Now().Unix()
}
