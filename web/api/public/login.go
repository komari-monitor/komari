package public

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"

	"github.com/gin-gonic/gin"
)

type LoginRequest struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	TwoFa        string `json:"2fa_code"`
	RecoveryCode string `json:"recovery_code"`
}

const sessionCookieMaxAge = 2592000

func setSessionCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "session_token",
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   utils.GetScheme(c) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func Login(c *gin.Context) {
	DisablePasswordLogin, _ := config.GetAs[bool](config.DisablePasswordLoginKey, false)
	if DisablePasswordLogin {
		api.RespondError(c, http.StatusForbidden, "Password login is disabled")
		return
	}

	var data LoginRequest
	if err := c.ShouldBindJSON(&data); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}
	if data.Username == "" || data.Password == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: Username and password are required")
		return
	}

	ua := auditlog.Truncate(strings.TrimSpace(c.Request.UserAgent()), 160)
	clientIP := c.ClientIP()
	if limited, retryAfter := accounts.CheckLoginRateLimit(data.Username, clientIP); limited {
		msg := fmt.Sprintf("Login blocked (rate limit): username=%s", data.Username)
		if ua != "" {
			msg += ", ua=" + ua
		}
		auditlog.Log(clientIP, "", msg, "warn")
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		api.RespondError(c, http.StatusTooManyRequests, fmt.Sprintf("Too many login attempts. Try again in %d seconds.", retryAfter))
		return
	}

	uuid, success := accounts.CheckPassword(data.Username, data.Password)
	if !success {
		accounts.RecordLoginFailure(data.Username, clientIP)
		msg := fmt.Sprintf("Login failed (password): username=%s, reason=invalid credentials", data.Username)
		if ua != "" {
			msg += ", ua=" + ua
		}
		auditlog.Log(clientIP, "", msg, "warn")
		api.RespondError(c, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	// 2FA
	user, _ := accounts.GetUserByUUID(uuid)
	userLabel := auditlog.FormatUser(user.Username, uuid)
	used2FA := user.TwoFactor != ""
	var twoFAResult *accounts.Verify2FAResult
	if used2FA { // 开启了2FA
		twoFaInput := strings.TrimSpace(data.TwoFa)
		if twoFaInput == "" {
			twoFaInput = strings.TrimSpace(data.RecoveryCode)
		}
		if twoFaInput == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"status":       "error",
				"message":      "2FA code is required",
				"requires_2fa": true,
			})
			return
		}
		res, verifyErr := accounts.Verify2FaWithOptions(uuid, twoFaInput, accounts.Verify2FAOptions{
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
			msg := fmt.Sprintf("Login failed (password): user=%s, reason=2FA rate limited", userLabel)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(clientIP, uuid, msg, "warn")
			c.Header("Retry-After", strconv.Itoa(res.RetryAfterSeconds))
			api.RespondError(c, http.StatusTooManyRequests, fmt.Sprintf("Too many failed 2FA attempts. Try again in %d seconds.", res.RetryAfterSeconds))
			return
		}
		if res.Replayed {
			msg := fmt.Sprintf("Login failed (password): user=%s, reason=replayed 2FA code", userLabel)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(c.ClientIP(), uuid, msg, "warn")
			api.RespondError(c, http.StatusUnauthorized, "This 2FA code has already been used. Please wait for the next code.")
			return
		}
		if !res.Valid {
			msg := fmt.Sprintf("Login failed (password): user=%s, reason=invalid 2FA code", userLabel)
			if ua != "" {
				msg += ", ua=" + ua
			}
			auditlog.Log(c.ClientIP(), uuid, msg, "warn")
			api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
			return
		}
		twoFAResult = res
	}
	// Create session
	accounts.ResetLoginRateLimit(data.Username, clientIP)
	session, err := accounts.CreateSession(uuid, sessionCookieMaxAge, c.Request.UserAgent(), clientIP, "password")
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to create session: "+err.Error())
		return
	}
	setSessionCookie(c, session, sessionCookieMaxAge)
	msg := fmt.Sprintf("Logged in (password): user=%s, 2fa=%t", userLabel, used2FA)
	if used2FA && twoFAResult != nil {
		msg = fmt.Sprintf("Logged in (password): user=%s, 2fa=%s", userLabel, twoFAResult.Method)
		if twoFAResult.Method == "recovery_code" {
			msg += fmt.Sprintf(", recovery_codes_remaining=%d", twoFAResult.RecoveryRemaining)
		}
	}
	if ua != "" {
		msg += ", ua=" + ua
	}
	auditlog.Log(c.ClientIP(), uuid, msg, "login")
	resp := gin.H{"set-cookie": gin.H{"session_token": session}}
	if twoFAResult != nil && twoFAResult.Method == "recovery_code" {
		resp["recovery_code_used"] = true
		resp["recovery_codes_remaining"] = twoFAResult.RecoveryRemaining
	}
	api.RespondSuccess(c, resp)
}
func Logout(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	actorUUID := ""
	msg := "Logged out"
	if session != "" {
		if user, err := accounts.GetUserBySession(session); err == nil {
			actorUUID = user.UUID
			msg = fmt.Sprintf("Logged out: user=%s, session=%s", auditlog.FormatUser(user.Username, user.UUID), auditlog.MaskToken(session))
		} else {
			msg = fmt.Sprintf("Logged out: session=%s", auditlog.MaskToken(session))
		}
	}
	accounts.DeleteSession(session)
	setSessionCookie(c, "", -1)
	auditlog.Log(c.ClientIP(), actorUUID, msg, "logout")
	c.Redirect(302, "/")
}
