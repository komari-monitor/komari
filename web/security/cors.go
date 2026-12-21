package security

import (
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/internal/config"
)

// CorsController 保存 CORS 中间件的可热更新状态。
//
// 相比过去把 config.Subscribe 直接埋在中间件闭包里，这里把「当前配置」抽成显式对象：
//   - 需要热更新的状态集中在 controller 上，由外部（启动生命周期里的 reload 管理器）
//     统一调用 Update，避免订阅逻辑散落在中间件内部。
//   - Middleware() 只负责读取当前状态并执行 CORS 校验，不再自行订阅配置事件。
type CorsController struct {
	mu             sync.RWMutex
	enabled        bool
	allowedOrigins string
}

// NewCorsController 使用初始配置构造一个 CORS 控制器。
func NewCorsController(enabled bool, allowedOrigins string) *CorsController {
	return &CorsController{
		enabled:        enabled,
		allowedOrigins: allowedOrigins,
	}
}

// Update 根据配置事件刷新 CORS 相关状态。返回是否有字段发生变化。
func (ctrl *CorsController) Update(event config.ConfigEvent) bool {
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	changed := false
	if ok, t := config.IsChangedT[bool](event, config.CorsOriginCheckEnabledKey); ok {
		ctrl.enabled = t
		changed = true
	}
	if ok, t := config.IsChangedT[string](event, config.CorsAllowedOriginsKey); ok {
		ctrl.allowedOrigins = t
		changed = true
	}
	return changed
}

func (ctrl *CorsController) snapshot() (bool, string) {
	ctrl.mu.RLock()
	defer ctrl.mu.RUnlock()
	return ctrl.enabled, ctrl.allowedOrigins
}

// Middleware 返回读取当前控制器状态的 gin 中间件。
func (ctrl *CorsController) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isAPIRequestPath(c.Request.URL.Path) {
			c.Next()
			return
		}

		corsEnabled, corsAllowedOrigins := ctrl.snapshot()

		if !corsEnabled {
			c.Next()
			return
		}

		origin := c.GetHeader("Origin")
		allowOrigin := ""
		allowCredentials := false
		if origin != "" && (IsAPIKeyRequestWithIP(c.Request, c.ClientIP()) ||
			OriginMatchesHost(origin, c.Request.Host) ||
			OriginInAllowlist(origin, corsAllowedOrigins)) {
			allowOrigin = origin
			allowCredentials = true
		}

		if origin != "" && allowOrigin == "" && (isPublicMCPOAuthPath(c.Request.URL.Path) || IsAuthorizationPreflight(c.Request)) {
			allowOrigin = origin
			allowCredentials = false
		}

		if allowOrigin != "" {
			c.Header("Access-Control-Allow-Origin", allowOrigin)
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Origin, Content-Length, Content-Type, Authorization, Accept, X-CSRF-Token, X-Requested-With, Set-Cookie, X-2FA-Code, X-Two-Factor-Code, X-Recovery-Code, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID")
			c.Header("Access-Control-Expose-Headers", "Content-Length, Authorization, Set-Cookie, X-Pprof-Truncated, X-Pprof-Preview-Mode, Mcp-Session-Id, MCP-Protocol-Version, WWW-Authenticate")
			if allowCredentials {
				c.Header("Access-Control-Allow-Credentials", "true")
			}
			c.Header("Access-Control-Max-Age", "43200") // 12 hours
		}

		if c.Request.Method == http.MethodOptions {
			if allowOrigin != "" {
				c.AbortWithStatus(http.StatusNoContent)
			} else {
				c.AbortWithStatus(http.StatusForbidden)
			}
			return
		}

		if origin != "" && allowOrigin == "" {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}

		c.Next()
	}
}

func isAPIRequestPath(path string) bool {
	return path == "/api" ||
		strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/.well-known/oauth-") ||
		strings.HasPrefix(path, "/.well-known/openid-configuration")
}

// isPublicMCPOAuthPath returns true for non-cookie MCP / OAuth discovery, DCR, token, and revocation endpoints.
// Endpoints that rely on browser session cookies (e.g. /api/mcp/oauth/authorize/info and /api/mcp/oauth/decision)
// MUST NOT be listed here.
func isPublicMCPOAuthPath(path string) bool {
	if strings.HasPrefix(path, "/.well-known/oauth-") {
		return true
	}
	if path == "/.well-known/openid-configuration" || strings.HasPrefix(path, "/.well-known/openid-configuration/") {
		return true
	}
	switch path {
	case "/api/mcp", "/api/mcp/oauth/register", "/api/mcp/oauth/token", "/api/mcp/oauth/revoke":
		return true
	default:
		return false
	}
}
