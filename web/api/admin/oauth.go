package admin

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"
	"github.com/komari-monitor/komari/web/oauth"
)

// oauth.go
// 外部账号绑定/解绑：均要求交互式用户会话 + POST + 2FA 二次确认。
// 绑定接口返回 JSON { auth_url }，并将一次性 state 与当前用户 UUID 绑定在服务端缓存中。
// OIDC provider 配置的 get/set 已迁移为 RPC2 方法（见 web/rpc/jsonrpc/admin.provider.go）。

func BindingExternalAccount(c *gin.Context) {
	oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !oauthEnabled {
		api.RespondError(c, http.StatusForbidden, "OAuth is not enabled")
		return
	}
	provider := oauth.CurrentProvider()
	if provider == nil {
		api.RespondError(c, http.StatusInternalServerError, "OAuth provider is not configured")
		return
	}

	session, _ := c.Cookie("session_token")
	user, err := accounts.GetUserBySession(session)
	if err != nil {
		api.RespondError(c, http.StatusUnauthorized, "No active user session found")
		return
	}
	if user.SSOID != "" {
		api.RespondError(c, http.StatusConflict, "External account is already bound. Please unbind it first.")
		return
	}

	authURL, state := provider.GetAuthorizationURL(utils.GetCallbackURL(c))
	if authURL == "" || state == "" {
		api.RespondError(c, http.StatusInternalServerError, "Failed to initialize OAuth authorization URL")
		return
	}

	oauth.RegisterBindingState(state, user.UUID)
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		MaxAge:   int(oauth.FlowStateTTL.Seconds()),
		Secure:   utils.GetScheme(c) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	api.RespondSuccess(c, gin.H{"auth_url": authURL})
}

func UnbindExternalAccount(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	user, err := accounts.GetUserBySession(session)
	if err != nil {
		api.RespondError(c, http.StatusUnauthorized, "No active user session found")
		return
	}
	if err := accounts.UnbindExternalAccount(user.UUID); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to unbind external account: "+err.Error())
		return
	}
	msg := fmt.Sprintf("Unbound external account (OAuth): user=%s", auditlog.FormatUser(user.Username, user.UUID))
	if user.SSOID != "" {
		msg += ", previous_sso_id=" + user.SSOID
	}
	auditlog.Log(c.ClientIP(), user.UUID, msg, "warn")
	api.RespondSuccess(c, nil)
}
