package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
)

const (
	RoleAdmin  = "admin"
	RoleClient = "client"
	RoleGuest  = "guest"
)

// IdentityMiddleware 统一身份识别中间件，在路由栈最外层运行。
// 负责识别当前请求者身份（Admin / Client / Guest），并写入 Context。
// 身份识别统一委托给 IdentifyPrincipal;同时保留旧的 c.Set 键(role/uuid/
// api_key/session/client_uuid)以兼容现有 handler 与中间件。
func IdentityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := IdentifyPrincipal(c)
		SetPrincipal(c, p)

		// 写入兼容字段。
		c.Set("role", p.PrimaryRole())
		switch p.Type {
		case rpc.PrincipalAPIKey:
			// 记录 API Key ID 与名称，避免在 Context 中保留明文密钥
			c.Set("api_key", p.APIKeyID)
			c.Set("api_key_name", p.APIKeyName)
			c.Set("uuid", p.APIKeyID)
		case rpc.PrincipalUser:
			if session, err := c.Cookie("session_token"); err == nil && session != "" {
				c.Set("session", session)
				accounts.UpdateLatest(session, c.Request.UserAgent(), c.ClientIP())
			}
			c.Set("uuid", p.UserUUID)
		case rpc.PrincipalAgent:
			c.Set("client_uuid", p.ClientUUID)
		}

		c.Next()
	}
}

// RequireRole 声明式权限校验中间件，仅允许指定角色通过。
func RequireRole(allowedRoles ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		current := GetRole(c)
		for _, role := range allowedRoles {
			if current == role {
				c.Next()
				return
			}
		}
		RespondError(c, http.StatusUnauthorized, "Unauthorized.")
		c.Abort()
	}
}

// RequireScope 校验 API Key 调用是否具备指定权限范围；交互式用户会话直接放行。
func RequireScope(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p := GetPrincipal(c)
		if p == nil {
			RespondError(c, http.StatusUnauthorized, "Unauthorized.")
			c.Abort()
			return
		}
		if p.Type == rpc.PrincipalAPIKey && !p.HasScope(scope) {
			RespondError(c, http.StatusForbidden, "API key lacks required scope: "+scope)
			c.Abort()
			return
		}
		c.Next()
	}
}

// RequireUserSession 仅允许交互式用户会话访问，拒绝 API Key 凭证。
func RequireUserSession() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := GetPrincipal(c)
		if p == nil {
			RespondError(c, http.StatusUnauthorized, "Unauthorized.")
			c.Abort()
			return
		}
		if p.Type != rpc.PrincipalUser {
			RespondError(c, http.StatusForbidden, "This operation requires an interactive user session.")
			c.Abort()
			return
		}
		c.Next()
	}
}

// GetRole 获取当前请求的角色
func GetRole(c *gin.Context) string {
	if role := c.GetString("role"); role != "" {
		return role
	}
	return RoleGuest
}

// --- 私有站点访问控制 ---

var publicPaths = []string{
	"/ping",
	"/api/public",
	"/api/login",
	"/api/me",
	"/api/oauth",
	"/api/oauth_callback",
	"/api/version",
	"/api/recent",
	"/api/admin",    // 由 RequireRole 处理
	"/api/clients/", // 由 RequireRole 处理
	"/api/preview/",       // 预览令牌校验后放行
	"/api/mcp",            // MCP Streamable HTTP 入口（自带 API Key / OAuth 鉴权与 mcp_enabled 校验）
	"/api/mcp/oauth/",     // MCP OAuth 2.1 端点（自行校验会话与 mcp_enabled）
	"/.well-known/oauth-",               // OAuth 2.1 / RFC 9728 / RFC 8414 元数据发现
	"/.well-known/openid-configuration", // OpenID Connect Discovery 兼容元数据发现
}

// PrivateSiteMiddleware 私有站点访问控制。
// 依赖 IdentityMiddleware 已设置的 role，对未认证的访客在私有站点模式下进行拦截。
func PrivateSiteMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 已认证用户直接放行
		if GetRole(c) != RoleGuest {
			c.Next()
			return
		}

		path := c.Request.URL.Path

		// 公开路径直接放行
		for _, p := range publicPaths {
			if strings.HasPrefix(path, p) {
				c.Next()
				return
			}
		}

		// 非 API 路径直接放行（静态资源等）
		if !strings.HasPrefix(path, "/api") {
			c.Next()
			return
		}

		// 非私有站点直接放行
		privateSite, err := config.GetAs[bool](config.PrivateSiteKey, false)
		if err != nil {
			RespondError(c, http.StatusInternalServerError, "Failed to get configuration.")
			c.Abort()
			return
		}
		if !privateSite {
			c.Next()
			return
		}

		// 临时访问许可
		if hasTempAccess(c) {
			c.Next()
			return
		}

		RespondError(c, http.StatusUnauthorized, "Private site is enabled, please login first.")
		c.Abort()
	}
}

func hasTempAccess(c *gin.Context) bool {
	tempKey, err := c.Cookie("temp_key")
	if err != nil {
		return false
	}
	allowKey, err := config.GetAs[string]("tempory_share_token", "")
	if err != nil || allowKey == "" || len(tempKey) != len(allowKey) || subtle.ConstantTimeCompare([]byte(tempKey), []byte(allowKey)) != 1 {
		return false
	}
	expireAt, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	return err == nil && expireAt >= time.Now().Unix()
}

const (
	// maxClientTokenBodyBytes caps how much of a non-GET request body
	// IdentityMiddleware will peek for a legacy JSON {"token":...} credential.
	maxClientTokenBodyBytes int64 = 64 << 10 // 64 KiB
	// maxSensitiveBodyPeekBytes caps how much of a non-GET JSON body
	// sensitive 2FA/recovery helpers will peek before restoring the stream.
	maxSensitiveBodyPeekBytes int64 = 1 << 20 // 1 MiB
)

type restoredReadCloser struct {
	io.Reader
	io.Closer
}

func mayCarryJSONBody(r *http.Request) bool {
	if r == nil || r.Body == nil || r.Body == http.NoBody ||
		r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Content-Encoding")) != "" {
		return false
	}
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return false
		}
		mediaType = strings.ToLower(mediaType)
		if mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json") {
			return false
		}
	}
	return true
}

// peekJSONObjectBody reads at most maxBytes of c.Request.Body while restoring
// the full unread stream via io.MultiReader so large or streaming requests are
// never buffered into memory or truncated.
func peekJSONObjectBody(c *gin.Context, maxBytes int64) ([]byte, bool) {
	if c == nil || c.Request == nil || !mayCarryJSONBody(c.Request) {
		return nil, false
	}
	if c.Request.ContentLength > maxBytes {
		return nil, false
	}
	originalBody := c.Request.Body
	prefix, err := io.ReadAll(io.LimitReader(originalBody, maxBytes+1))
	if len(prefix) > 0 {
		c.Request.Body = &restoredReadCloser{
			Reader: io.MultiReader(bytes.NewReader(prefix), originalBody),
			Closer: originalBody,
		}
	}
	if err != nil || len(prefix) == 0 || int64(len(prefix)) > maxBytes {
		return nil, false
	}
	trimmed := bytes.TrimSpace(prefix)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	return trimmed, true
}

func extractClientToken(c *gin.Context) string {
	if token := c.Query("token"); token != "" {
		return token
	}
	// rpc2 约定:agent 经 ?Authorization=<token> 传入 client token。
	if token := c.Query("Authorization"); token != "" {
		return token
	}

	bodyBytes, ok := peekJSONObjectBody(c, maxClientTokenBodyBytes)
	if !ok {
		return ""
	}
	var body struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(bodyBytes, &body) == nil {
		return body.Token
	}
	return ""
}

func isApiKeyValid(apiKey string) bool {
	_, ok := accounts.AuthenticateAPIKey(apiKey, "", false)
	return ok
}
