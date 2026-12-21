package router

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/web/api"
	"github.com/komari-monitor/komari/web/api/admin"
	"github.com/komari-monitor/komari/web/api/client"
	public_api "github.com/komari-monitor/komari/web/api/public"
	"github.com/komari-monitor/komari/web/api/terminal"
	"github.com/komari-monitor/komari/web/filemanager"
	"github.com/komari-monitor/komari/web/mcp"
	"github.com/komari-monitor/komari/web/public"
	jsonRpc "github.com/komari-monitor/komari/web/rpc/jsonrpc"
)

// Register binds all HTTP, WebSocket, JSON-RPC and static frontend routes.
//
// 设计：JSON 类接口统一经声明式路由桥 jsonRpc.Bind 绑定到对应 RPC2 方法，
// 不再有 per-resource gin handler 层。仅二进制/流/重定向/特殊鉴权类接口保留为 REST handler。
func Register(r *gin.Engine) {
	r.Any("/ping", func(c *gin.Context) {
		c.String(200, "pong")
	})
	r.GET("/admin", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/admin/dashboard")
	})

	registerPublicRoutes(r)
	registerAgentRoutes(r)
	registerAdminRoutes(r)

	public.Static(r.Group("/"), func(handlers ...gin.HandlerFunc) {
		r.NoRoute(handlers...)
	})
}

// registerPublicRoutes 公开路由。JSON 读接口经 Bind 绑定到 public: 命名空间方法。
func registerPublicRoutes(r *gin.Engine) {
	// 非 JSON / 特殊流程，保留 REST handler。
	r.POST("/api/login", public_api.Login)
	r.GET("/api/logout", public_api.Logout)
	r.GET("/api/oauth", public_api.OAuth)
	r.GET("/api/oauth_callback", public_api.OAuthCallback)
	r.GET("/api/oauth/2fa/status", public_api.OAuth2FAStatus)
	r.POST("/api/oauth/2fa", public_api.VerifyOAuth2FA)
	r.DELETE("/api/oauth/2fa", public_api.CancelOAuth2FA)
	// 插件公开页面（visibility=public 的 iframe 页面），无需鉴权。
	r.GET("/api/plugin/:short/*filepath", public_api.ServePluginFile)
	// 短期文件预览令牌公开下载/上传入口，供 Office 在线预览或 agent/脚本大文件传输。
	r.GET("/api/preview/client/:uuid/file/download", filemanager.PreviewDownload)
	r.HEAD("/api/preview/client/:uuid/file/download", filemanager.PreviewDownload)
	r.POST("/api/preview/client/:uuid/file/upload", filemanager.PreviewUpload)
	r.PUT("/api/preview/client/:uuid/file/upload", filemanager.PreviewUpload)
	// /api/clients 是 WebSocket 端点（客户端发 "get"/"get <uuid>" 拉取在线列表与最新上报），
	// 非 JSON-RPC，保留为 WS handler。
	r.GET("/api/clients", api.GetClients)

	// JSON 接口 -> RPC2。
	r.GET("/api/me", jsonRpc.Bind("public:getMe", jsonRpc.WithRaw()))
	r.GET("/api/nodes", jsonRpc.Bind("public:getNodesInformation"))
	r.GET("/api/public", jsonRpc.Bind("public:getPublicSettings"))
	r.GET("/api/version", jsonRpc.Bind("public:getVersion"))
	r.GET("/api/recent/:uuid", jsonRpc.Bind("public:getClientRecentRecords", jsonRpc.WithPath("uuid")))
	r.GET("/api/records/load", jsonRpc.Bind("public:getRecordsByUUID", jsonRpc.WithQuery("uuid", "load_type", "hours")))
	r.GET("/api/records/ping", jsonRpc.Bind("public:getPingRecords", jsonRpc.WithQuery("uuid", "task_id", "hours")))
	r.GET("/api/task/ping", jsonRpc.Bind("public:getPublicPingTasks"))

	// JSON-RPC 直连入口。
	r.GET("/api/rpc2", jsonRpc.OnRpcRequest)
	r.POST("/api/rpc2", jsonRpc.OnRpcRequest)

	// MCP (Streamable HTTP) 入口：复用 API Key / OAuth 2.1 鉴权与 JSON-RPC 能力。
	r.GET("/api/mcp", mcp.HandleHTTP)
	r.POST("/api/mcp", mcp.HandleHTTP)
	r.DELETE("/api/mcp", mcp.HandleHTTP)

	// MCP OAuth 2.1 元数据与授权端点（受 mcp_enabled 门控）。
	r.GET("/.well-known/oauth-protected-resource", mcp.HandleProtectedResourceMetadata)
	r.GET("/.well-known/oauth-protected-resource/api/mcp", mcp.HandleProtectedResourceMetadata)
	r.GET("/.well-known/oauth-authorization-server", mcp.HandleAuthorizationServerMetadata)
	r.GET("/.well-known/oauth-authorization-server/api/mcp", mcp.HandleAuthorizationServerMetadata)
	r.GET("/.well-known/openid-configuration", mcp.HandleAuthorizationServerMetadata)
	r.GET("/.well-known/openid-configuration/api/mcp", mcp.HandleAuthorizationServerMetadata)
	r.POST("/api/mcp/oauth/register", mcp.HandleOAuthRegister)
	r.GET("/api/mcp/oauth/authorize", mcp.HandleOAuthAuthorize)
	r.GET("/api/mcp/oauth/authorize/info", mcp.HandleOAuthAuthorizeInfo)
	r.POST("/api/mcp/oauth/decision", mcp.HandleOAuthDecision)
	r.POST("/api/mcp/oauth/token", mcp.HandleOAuthToken)
	r.POST("/api/mcp/oauth/revoke", mcp.HandleOAuthRevoke)
}

// registerAgentRoutes agent（客户端）上报与拉取路由。
func registerAgentRoutes(r *gin.Engine) {
	// AutoDiscovery 注册使用独立的 Authorization key 鉴权，保留 REST handler。
	r.POST("/api/clients/register", client.RegisterClient)

	tokenAuthorized := r.Group("/api/clients", api.RequireRole(api.RoleAdmin, api.RoleClient))
	{
		// Agent 上报统一使用 v2 JSON-RPC。
		tokenAuthorized.GET("/v2/rpc", client.WebSocketV2RPC)
		tokenAuthorized.POST("/v2/rpc", client.UploadV2RPC)
		// File data uses a short-lived, raw HTTP stream opened by a file RPC.
		tokenAuthorized.GET("/transfer/:id", filemanager.AgentTransfer)
		tokenAuthorized.POST("/transfer/:id", filemanager.AgentTransfer)
		tokenAuthorized.GET("/terminal", terminal.EstablishConnection)
	}
}

// registerAdminRoutes 管理员路由。除二进制/流类外全部经 Bind 绑定到 admin: 命名空间方法。
func registerAdminRoutes(r *gin.Engine) {
	g := r.Group("/api/admin", api.RequireRole(api.RoleAdmin))
	admin.RegisterPprofRoutes(g)

	// --- 二进制/流/重定向类，保留 REST handler ---
	g.GET("/download/backup", api.RequireScope(rpc.ScopeSystemWrite), admin.DownloadBackup)
	uploadHandler := admin.NewArchiveUploadHandler()
	uploadGroup := g.Group("/upload", api.RequireScope(rpc.ScopeSystemWrite))
	{
		uploadGroup.POST("/init", uploadHandler.Init)
		uploadGroup.POST("/chunk", uploadHandler.Chunk)
		uploadGroup.POST("/merge", uploadHandler.Merge)
		uploadGroup.POST("/cancel", uploadHandler.Cancel)
	}
	g.GET("/test/geoip", jsonRpc.Bind("admin:testGeoip", jsonRpc.WithQuery("ip")))
	g.POST("/test/sendMessage", jsonRpc.Bind("admin:testSendMessage"))
	g.POST("/update/mmdb", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdateMmdbGeoIP)
	g.POST("/update/user", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdateUser)
	g.PUT("/update/favicon", api.RequireScope(rpc.ScopeSystemWrite), admin.UploadFavicon)
	g.POST("/update/favicon", api.RequireScope(rpc.ScopeSystemWrite), admin.DeleteFavicon)

	// theme 的安装流程通过统一的分片上传接口；其余主题接口保留 REST handler。
	theme := g.Group("/theme")
	{
		theme.GET("/list", api.RequireScope(rpc.ScopeSystemRead), admin.ListThemes)
		theme.POST("/delete", api.RequireScope(rpc.ScopeSystemWrite), admin.DeleteTheme)
		theme.GET("/set", api.RequireScope(rpc.ScopeSystemWrite), admin.SetTheme)
		theme.POST("/update", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdateTheme)
		theme.POST("/import", api.RequireScope(rpc.ScopeSystemWrite), admin.ImportTheme)
		theme.POST("/settings", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdateThemeSettings)
		theme.GET("/market/sources", api.RequireScope(rpc.ScopeSystemRead), admin.ListThemeMarketSources)
		theme.POST("/market/sources", api.RequireScope(rpc.ScopeSystemWrite), admin.CreateThemeMarketSource)
		theme.PUT("/market/sources/:id", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdateThemeMarketSource)
		theme.DELETE("/market/sources/:id", api.RequireScope(rpc.ScopeSystemWrite), admin.DeleteThemeMarketSource)
		theme.GET("/market/catalog", api.RequireScope(rpc.ScopeSystemRead), admin.ListThemeMarketCatalog)
		theme.POST("/market/install", api.RequireScope(rpc.ScopeSystemWrite), admin.InstallThemeFromMarket)
	}

	// 2FA 含二维码 / 敏感操作，仅允许交互式用户会话访问。
	twoFactor := g.Group("/2fa", api.RequireUserSession())
	{
		twoFactor.GET("/status", admin.Get2FAStatus)
		twoFactor.POST("/setup", admin.Setup2FA)
		twoFactor.GET("/generate", admin.Generate2FA)
		twoFactor.POST("/enable", admin.Enable2FA)
		twoFactor.POST("/verify", admin.Verify2FAStepUp)
		twoFactor.DELETE("/verify", admin.Revoke2FAStepUp)
		twoFactor.POST("/recovery-codes/regenerate", api.RequireSensitive2FA(), admin.Regenerate2FARecoveryCodes)
		twoFactor.POST("/disable", api.RequireStrictSensitive2FA(true), admin.Disable2FA)
	}

	// API Key 管理：仅允许交互式用户会话访问。
	apiKeys := g.Group("/api-keys", api.RequireUserSession())
	{
		apiKeys.GET("", admin.ListAPIKeys)
		apiKeys.GET("/", admin.ListAPIKeys)
		apiKeys.POST("", api.RequireSensitive2FA(), admin.CreateAPIKey)
		apiKeys.POST("/", api.RequireSensitive2FA(), admin.CreateAPIKey)
		apiKeys.PATCH("/:id", admin.UpdateAPIKey)
		apiKeys.POST("/:id/rotate", api.RequireSensitive2FA(), admin.RotateAPIKey)
		apiKeys.DELETE("/:id", admin.DeleteAPIKey)
	}

	// oauth2 绑定/解绑要求交互式用户会话 + POST + 2FA 二次确认。
	oauth2 := g.Group("/oauth2", api.RequireUserSession())
	{
		oauth2.POST("/bind", api.RequireSensitive2FA(), admin.BindingExternalAccount)
		oauth2.POST("/unbind", api.RequireSensitive2FA(), admin.UnbindExternalAccount)
	}

	// --- 以下全部 JSON -> RPC2 ---

	// tasks（远程执行）
	task := g.Group("/task")
	{
		task.GET("/all", jsonRpc.Bind("admin:getTasks"))
		task.POST("/exec", api.RequireSensitive2FA(), jsonRpc.Bind("admin:exec"))
		task.GET("/:task_id", jsonRpc.Bind("admin:getTaskById", jsonRpc.WithPath("task_id")))
		task.GET("/:task_id/result", jsonRpc.Bind("admin:getTaskResultsByTaskId", jsonRpc.WithPath("task_id")))
		task.GET("/:task_id/result/:uuid", jsonRpc.Bind("admin:getSpecificTaskResult", jsonRpc.WithPath("task_id", "uuid")))
		task.GET("/client/:uuid", jsonRpc.Bind("admin:getTasksByClientId", jsonRpc.WithPath("uuid")))
	}

	// settings
	settings := g.Group("/settings")
	{
		settings.GET("/", jsonRpc.Bind("admin:getSettings"))
		settings.POST("/", jsonRpc.Bind("admin:editSettings"))
		settings.POST("/oidc", jsonRpc.Bind("admin:setOidcProvider"))
		settings.GET("/oidc", jsonRpc.Bind("admin:getOidcProvider", jsonRpc.WithQuery("provider")))
	}

	// database storage inspection and maintenance
	databaseGroup := g.Group("/database")
	{
		databaseGroup.GET("/size", jsonRpc.Bind("admin:getDatabaseSize"))
		databaseGroup.POST("/vacuum", jsonRpc.Bind("admin:vacuumDatabase"))
	}

	// clients
	clientGroup := g.Group("/client")
	{
		clientGroup.POST("/add", jsonRpc.Bind("admin:addClient", jsonRpc.WithFlat()))
		clientGroup.GET("/list", jsonRpc.Bind("admin:listClients", jsonRpc.WithRaw()))
		clientGroup.GET("/:uuid", jsonRpc.Bind("admin:getClient", jsonRpc.WithPath("uuid"), jsonRpc.WithRaw()))
		clientGroup.POST("/:uuid/edit", jsonRpc.Bind("admin:editClient", jsonRpc.WithPath("uuid")))
		clientGroup.POST("/:uuid/remove", jsonRpc.Bind("admin:removeClient", jsonRpc.WithPath("uuid")))
		clientGroup.GET("/:uuid/traffic", jsonRpc.Bind("admin:getClientTraffic", jsonRpc.WithPath("uuid"), jsonRpc.WithQuery("check_agent_config")))
		clientGroup.POST("/:uuid/traffic/config", jsonRpc.Bind("admin:updateClientTrafficConfig", jsonRpc.WithPath("uuid")))
		clientGroup.POST("/:uuid/traffic/calibrate", jsonRpc.Bind("admin:calibrateClientTraffic", jsonRpc.WithPath("uuid")))
		clientGroup.POST("/:uuid/traffic/reset", jsonRpc.Bind("admin:resetClientTrafficCycle", jsonRpc.WithPath("uuid")))
		clientGroup.GET("/:uuid/token", jsonRpc.Bind("admin:getClientToken", jsonRpc.WithPath("uuid"), jsonRpc.WithFlat()))
		clientGroup.POST("/order", jsonRpc.Bind("admin:orderClients"))
		// RequestTerminal validates 2FA only when creating a new session. Reattach
		// requests are authenticated against the existing session owner so a short
		// network flap does not depend on the current TOTP window.
		clientGroup.GET("/:uuid/terminal", api.RequireScope(rpc.ScopeTerminalAccess), terminal.RequestTerminal)
		clientGroup.POST("/:uuid/file/upload", api.RequireScope(rpc.ScopeTerminalAccess), filemanager.Upload)
		clientGroup.PUT("/:uuid/file/upload", api.RequireScope(rpc.ScopeTerminalAccess), filemanager.Upload)
		clientGroup.GET("/:uuid/file/download", api.RequireScope(rpc.ScopeTerminalAccess), filemanager.Download)
		clientGroup.HEAD("/:uuid/file/download", api.RequireScope(rpc.ScopeTerminalAccess), filemanager.Download)
		clientGroup.GET("/:uuid/file/preview-token", api.RequireScope(rpc.ScopeTerminalAccess), filemanager.CreatePreviewToken)
	}

	// records
	record := g.Group("/record")
	{
		record.POST("/clear", jsonRpc.Bind("admin:clearRecords"))
		record.POST("/clear/all", jsonRpc.Bind("admin:clearAllRecords"))
	}

	// sessions
	session := g.Group("/session")
	{
		session.GET("/get", jsonRpc.Bind("admin:getSessions", jsonRpc.WithFlat()))
		session.POST("/remove", jsonRpc.Bind("admin:deleteSession"))
		session.POST("/remove/all", jsonRpc.Bind("admin:deleteAllSessions"))
	}

	g.GET("/logs", jsonRpc.Bind("admin:getLogs", jsonRpc.WithQuery("limit", "page", "msg_type", "q")))

	// plugins: 安装流程通过统一的分片上传接口，启停/列表/日志走 RPC2，市场对齐主题市场。
	pluginGroup := g.Group("/plugin")
	{
		pluginGroup.GET("/list", jsonRpc.Bind("admin:listPlugins"))
		pluginGroup.POST("/enabled", jsonRpc.Bind("admin:setPluginEnabled"))
		pluginGroup.GET("/logs", jsonRpc.Bind("admin:getPluginLogs", jsonRpc.WithQuery("short")))
		pluginGroup.GET("/market/sources", api.RequireScope(rpc.ScopeSystemRead), admin.ListPluginMarketSources)
		pluginGroup.POST("/market/sources", api.RequireScope(rpc.ScopeSystemWrite), admin.CreatePluginMarketSource)
		pluginGroup.PUT("/market/sources/:id", api.RequireScope(rpc.ScopeSystemWrite), admin.UpdatePluginMarketSource)
		pluginGroup.DELETE("/market/sources/:id", api.RequireScope(rpc.ScopeSystemWrite), admin.DeletePluginMarketSource)
		pluginGroup.GET("/market/catalog", api.RequireScope(rpc.ScopeSystemRead), admin.ListPluginMarketCatalog)
		pluginGroup.POST("/market/install", api.RequireScope(rpc.ScopeSystemWrite), admin.InstallPluginFromMarket)
		pluginGroup.POST("/delete", jsonRpc.Bind("admin:deletePlugin"))
		pluginGroup.GET("/configuration", jsonRpc.Bind("admin:getPluginConfiguration", jsonRpc.WithQuery("short")))
		pluginGroup.POST("/configuration", jsonRpc.Bind("admin:setPluginConfiguration"))
		// 插件注入的管理页面静态文件
		pluginGroup.GET("/:short/*filepath", api.RequireScope(rpc.ScopeSystemRead), admin.ServePluginFile)
	}

	// notifications
	notificationGroup := g.Group("/notification")
	{
		notificationGroup.GET("/channels", jsonRpc.Bind("admin:listNotificationChannels"))
		notificationGroup.GET("/channel/configuration", jsonRpc.Bind("admin:getNotificationChannelConfiguration", jsonRpc.WithQuery("id")))
		notificationGroup.POST("/channel/configuration", jsonRpc.Bind("admin:setNotificationChannelConfiguration"))
		notificationGroup.GET("/offline", jsonRpc.Bind("admin:listOfflineNotifications"))
		notificationGroup.POST("/offline/edit", jsonRpc.Bind("admin:editOfflineNotification"))
		notificationGroup.POST("/offline/enable", jsonRpc.Bind("admin:enableOfflineNotification"))
		notificationGroup.POST("/offline/disable", jsonRpc.Bind("admin:disableOfflineNotification"))
	}

	// ping tasks
	pingTask := g.Group("/ping")
	{
		pingTask.GET("/", jsonRpc.Bind("admin:getAllPingTasks"))
		pingTask.POST("/add", jsonRpc.Bind("admin:addPingTask"))
		pingTask.POST("/delete", jsonRpc.Bind("admin:deletePingTask"))
		pingTask.POST("/edit", jsonRpc.Bind("admin:editPingTask"))
		pingTask.POST("/order", jsonRpc.Bind("admin:orderPingTask"))
	}
}
