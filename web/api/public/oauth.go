package public

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"
	"github.com/komari-monitor/komari/web/oauth"
)

const oauth2FACookieName = "oauth_2fa_token"

func setOAuthCookie(c *gin.Context, name, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   utils.GetScheme(c) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// /api/oauth
func OAuth(c *gin.Context) {
	oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !oauthEnabled {
		c.JSON(http.StatusForbidden, gin.H{"status": "error", "error": "OAuth is not enabled"})
		return
	}
	provider := oauth.CurrentProvider()
	if provider == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "OAuth provider is not configured"})
		return
	}

	authURL, state := provider.GetAuthorizationURL(utils.GetCallbackURL(c))
	if authURL == "" || state == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "Failed to initialize OAuth authorization URL"})
		return
	}

	setOAuthCookie(c, "oauth_state", state, int(oauth.FlowStateTTL.Seconds()))
	c.Redirect(http.StatusFound, authURL)
}

// /api/oauth_callback
func OAuthCallback(c *gin.Context) {
	// 始终先清除一次性 Cookie
	state, _ := c.Cookie("oauth_state")
	setOAuthCookie(c, "oauth_state", "", -1)
	setOAuthCookie(c, "binding_external_account", "", -1)

	oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !oauthEnabled {
		c.JSON(http.StatusForbidden, gin.H{"status": "error", "error": "OAuth is not enabled"})
		return
	}
	provider := oauth.CurrentProvider()
	if provider == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "OAuth provider is not configured"})
		return
	}

	// 严格常量时间校验 state，防止跨站 CSRF / 账号绑定劫持
	queryState := c.Query("state")
	if state == "" || queryState == "" || len(state) != len(queryState) || subtle.ConstantTimeCompare([]byte(state), []byte(queryState)) != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Invalid state"})
		return
	}

	// 一次性消费服务端绑定意图（由 POST /api/admin/oauth2/bind 注册）
	bindUserUUID, isBinding := oauth.ConsumeBindingState(state)

	providerName := provider.GetName()
	queries := make(map[string]string)
	for key, values := range c.Request.URL.Query() {
		if len(values) > 0 {
			queries[key] = values[0]
		}
	}
	oidcUser, err := provider.OnCallback(c, state, queries, utils.GetCallbackURL(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "Failed to get user info: " + err.Error()})
		return
	}

	// ID 作为 SSO ID
	ssoID := fmt.Sprintf("%s_%s", providerName, oidcUser.UserId)

	if isBinding {
		session, _ := c.Cookie("session_token")
		user, err := accounts.GetUserBySession(session)
		if err != nil || user.UUID != bindUserUUID {
			c.JSON(http.StatusForbidden, gin.H{"status": "error", "message": "Binding failed"})
			return
		}
		if user.SSOID != "" {
			c.JSON(http.StatusConflict, gin.H{"status": "error", "message": "External account is already bound"})
			return
		}
		if err := accounts.BindingExternalAccount(user.UUID, ssoID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Binding failed"})
			return
		}
		auditlog.Log(
			c.ClientIP(),
			user.UUID,
			fmt.Sprintf("Bound external account (OAuth): user=%s, provider=%s, sso_id=%s", auditlog.FormatUser(user.Username, user.UUID), providerName, ssoID),
			"login",
		)
		c.Redirect(http.StatusFound, "/admin/account")
		return
	}

	// OAuth 登录流程
	user, err := accounts.GetUserBySSO(ssoID)
	if err != nil {
		auditlog.Log(
			c.ClientIP(),
			"",
			fmt.Sprintf("OAuth login failed: provider=%s, sso_id=%s, reason=account not bound", providerName, ssoID),
			"warn",
		)
		c.JSON(http.StatusUnauthorized, gin.H{
			"status":  "error",
			"message": "please log in and bind your external account first.",
		})
		return
	}

	// 账号已启用 2FA：不直接签发会话，转入短时 OAuth 2FA 验证步骤
	if user.TwoFactor != "" {
		pendingToken := oauth.CreatePending2FA(oauth.Pending2FA{
			UserUUID:     user.UUID,
			Username:     user.Username,
			ProviderName: providerName,
			SSOID:        ssoID,
			CreatedAt:    time.Now().UTC(),
		})
		setOAuthCookie(c, oauth2FACookieName, pendingToken, int(oauth.Pending2FATTL.Seconds()))
		auditlog.Log(
			c.ClientIP(),
			user.UUID,
			fmt.Sprintf("OAuth login awaiting 2FA: user=%s, provider=%s, sso_id=%s", auditlog.FormatUser(user.Username, user.UUID), providerName, ssoID),
			"login",
		)
		c.Redirect(http.StatusFound, "/admin/login?oauth_2fa=1")
		return
	}

	// 未启用 2FA：创建会话
	session, err := accounts.CreateSession(user.UUID, sessionCookieMaxAge, c.Request.UserAgent(), c.ClientIP(), "oauth")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
		return
	}

	setSessionCookie(c, session, sessionCookieMaxAge)
	ua := auditlog.Truncate(strings.TrimSpace(c.Request.UserAgent()), 160)
	msg := fmt.Sprintf("Logged in (OAuth): user=%s, provider=%s, sso_id=%s, 2fa=false", auditlog.FormatUser(user.Username, user.UUID), providerName, ssoID)
	if ua != "" {
		msg += ", ua=" + ua
	}
	auditlog.Log(c.ClientIP(), user.UUID, msg, "login")
	c.Redirect(http.StatusFound, "/admin/dashboard")
}

// GET /api/oauth/2fa/status
func OAuth2FAStatus(c *gin.Context) {
	token, _ := c.Cookie(oauth2FACookieName)
	pending, ok := oauth.GetPending2FA(token)
	if !ok {
		if token != "" {
			setOAuthCookie(c, oauth2FACookieName, "", -1)
		}
		api.RespondSuccess(c, gin.H{"pending": false})
		return
	}
	api.RespondSuccess(c, gin.H{
		"pending":  true,
		"username": pending.Username,
		"provider": pending.ProviderName,
	})
}

// DELETE /api/oauth/2fa
func CancelOAuth2FA(c *gin.Context) {
	if token, err := c.Cookie(oauth2FACookieName); err == nil && token != "" {
		oauth.DeletePending2FA(token)
	}
	setOAuthCookie(c, oauth2FACookieName, "", -1)
	api.RespondSuccess(c, nil)
}

// POST /api/oauth/2fa
func VerifyOAuth2FA(c *gin.Context) {
	token, _ := c.Cookie(oauth2FACookieName)
	pending, ok := oauth.GetPending2FA(token)
	if !ok {
		setOAuthCookie(c, oauth2FACookieName, "", -1)
		api.RespondError(c, http.StatusUnauthorized, "OAuth 2FA session expired. Please sign in again.")
		return
	}

	oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !oauthEnabled {
		oauth.DeletePending2FA(token)
		setOAuthCookie(c, oauth2FACookieName, "", -1)
		api.RespondError(c, http.StatusForbidden, "OAuth is not enabled")
		return
	}

	var req struct {
		TwoFa        string `json:"2fa_code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}

	twoFaInput := strings.TrimSpace(req.TwoFa)
	if twoFaInput == "" {
		twoFaInput = strings.TrimSpace(req.RecoveryCode)
	}
	if twoFaInput == "" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"status":       "error",
			"message":      "2FA code is required",
			"requires_2fa": true,
		})
		return
	}

	user, err := accounts.GetUserByUUID(pending.UserUUID)
	if err != nil || user.SSOID != pending.SSOID {
		oauth.DeletePending2FA(token)
		setOAuthCookie(c, oauth2FACookieName, "", -1)
		api.RespondError(c, http.StatusUnauthorized, "OAuth account binding is no longer valid. Please sign in again.")
		return
	}

	clientIP := c.ClientIP()
	ua := auditlog.Truncate(strings.TrimSpace(c.Request.UserAgent()), 160)
	userLabel := auditlog.FormatUser(user.Username, user.UUID)

	var twoFAResult *accounts.Verify2FAResult
	if user.TwoFactor != "" {
		res, verifyErr := accounts.Verify2FaWithOptions(user.UUID, twoFaInput, accounts.Verify2FAOptions{
			AllowRecoveryCode: true,
			PreventReplay:     true,
			CheckRateLimit:    true,
			ClientIP:          clientIP,
		})
		if verifyErr != nil {
			api.RespondError(c, http.StatusInternalServerError, "Failed to verify 2FA: "+verifyErr.Error())
			return
		}
		if res.RateLimited {
			msg := fmt.Sprintf("Login failed (OAuth): user=%s, provider=%s, reason=2FA rate limited", userLabel, pending.ProviderName)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(clientIP, user.UUID, msg, "warn")
			c.Header("Retry-After", strconv.Itoa(res.RetryAfterSeconds))
			api.RespondError(c, http.StatusTooManyRequests, fmt.Sprintf("Too many failed 2FA attempts. Try again in %d seconds.", res.RetryAfterSeconds))
			return
		}
		if res.Replayed {
			msg := fmt.Sprintf("Login failed (OAuth): user=%s, provider=%s, reason=replayed 2FA code", userLabel, pending.ProviderName)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(clientIP, user.UUID, msg, "warn")
			api.RespondError(c, http.StatusUnauthorized, "This 2FA code has already been used. Please wait for the next code.")
			return
		}
		if !res.Valid {
			msg := fmt.Sprintf("Login failed (OAuth): user=%s, provider=%s, reason=invalid 2FA code", userLabel, pending.ProviderName)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(clientIP, user.UUID, msg, "warn")
			api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
			return
		}
		twoFAResult = res
	}

	oauth.DeletePending2FA(token)
	setOAuthCookie(c, oauth2FACookieName, "", -1)

	session, err := accounts.CreateSession(user.UUID, sessionCookieMaxAge, c.Request.UserAgent(), clientIP, "oauth")
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to create session: "+err.Error())
		return
	}
	setSessionCookie(c, session, sessionCookieMaxAge)

	msg := fmt.Sprintf("Logged in (OAuth): user=%s, provider=%s, sso_id=%s, 2fa=true", userLabel, pending.ProviderName, pending.SSOID)
	if twoFAResult != nil {
		msg = fmt.Sprintf("Logged in (OAuth): user=%s, provider=%s, sso_id=%s, 2fa=%s", userLabel, pending.ProviderName, pending.SSOID, twoFAResult.Method)
		if twoFAResult.Method == "recovery_code" {
			msg += fmt.Sprintf(", recovery_codes_remaining=%d", twoFAResult.RecoveryRemaining)
		}
	}
	if ua != "" {
		msg += ", ua=" + ua
	}
	auditlog.Log(clientIP, user.UUID, msg, "login")

	resp := gin.H{}
	if twoFAResult != nil && twoFAResult.Method == "recovery_code" {
		resp["recovery_code_used"] = true
		resp["recovery_codes_remaining"] = twoFAResult.RecoveryRemaining
	}
	api.RespondSuccess(c, resp)
}
