package admin

import (
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"
	"github.com/pquerna/otp/totp"
)

func currentSessionToken(c *gin.Context) string {
	if session := c.GetString("session"); session != "" {
		return session
	}
	if session, err := c.Cookie("session_token"); err == nil && session != "" {
		return session
	}
	return ""
}

func Get2FAStatus(c *gin.Context) {
	userUUID := c.GetString("uuid")
	status, err := accounts.Get2FAStatus(userUUID)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to get 2FA status: "+err.Error())
		return
	}
	if status.Enabled {
		if session := currentSessionToken(c); session != "" {
			if exp, ok := accounts.GetStepUpExpiry(session, userUUID, c.ClientIP()); ok {
				status.StepUpExpiresAt = &exp
			}
		}
	}
	api.RespondSuccess(c, status)
}

func Setup2FA(c *gin.Context) {
	userUUID := c.GetString("uuid")
	res, err := accounts.Start2FASetup(userUUID)
	if err != nil {
		if errors.Is(err, accounts.Err2FAAlreadyEnabled) {
			api.RespondError(c, http.StatusConflict, err.Error())
			return
		}
		api.RespondError(c, http.StatusInternalServerError, "Failed to setup 2FA: "+err.Error())
		return
	}
	api.RespondSuccess(c, res)
}

func Generate2FA(c *gin.Context) {
	userUUID := c.GetString("uuid")
	if userUUID != "" {
		if secret, img, err := accounts.Generate2FaForUser(userUUID); err == nil {
			set2FASecretCookie(c, secret, 1800)
			c.Header("Content-Type", "image/png")
			c.Writer.WriteHeader(http.StatusOK)
			_ = png.Encode(c.Writer, img)
			return
		}
	}
	secret, img, err := accounts.Generate2Fa()
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to generate 2FA: "+err.Error())
		return
	}
	set2FASecretCookie(c, secret, 1800)
	c.Header("Content-Type", "image/png")
	c.Writer.WriteHeader(http.StatusOK)
	_ = png.Encode(c.Writer, img)
}

func set2FASecretCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "2fa_secret",
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   utils.GetScheme(c) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func Enable2FA(c *gin.Context) {
	userUUID := c.GetString("uuid")
	if userUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req struct {
		SetupToken string `json:"setup_token"`
		Code       string `json:"code"`
		TwoFa      string `json:"2fa_code"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}
	}

	code := strings.TrimSpace(req.Code)
	if code == "" {
		code = strings.TrimSpace(req.TwoFa)
	}
	if code == "" {
		code = strings.TrimSpace(c.Query("code"))
	}

	if req.SetupToken != "" {
		if code == "" {
			api.RespondError(c, http.StatusBadRequest, "2FA code is required")
			return
		}
		codes, err := accounts.Confirm2FASetup(userUUID, req.SetupToken, code)
		if err != nil {
			switch {
			case errors.Is(err, accounts.Err2FAAlreadyEnabled):
				api.RespondError(c, http.StatusConflict, err.Error())
			case errors.Is(err, accounts.Err2FASetupInvalid), errors.Is(err, accounts.Err2FACodeInvalid):
				api.RespondError(c, http.StatusBadRequest, err.Error())
			default:
				api.RespondError(c, http.StatusInternalServerError, "Failed to enable 2FA: "+err.Error())
			}
			return
		}
		if session := currentSessionToken(c); session != "" {
			accounts.GrantStepUp(session, userUUID, c.ClientIP())
		}
		auditlog.Log(c.ClientIP(), userUUID, "2FA enabled: user="+auditlog.FormatUserUUID(userUUID), "warn")
		api.RespondSuccessMessage(c, "2FA enabled successfully", gin.H{"recovery_codes": codes})
		return
	}

	// Legacy cookie + query path
	secret, _ := c.Cookie("2fa_secret")
	if secret == "" || code == "" {
		api.RespondError(c, http.StatusBadRequest, "2FA secret or code not provided")
		return
	}
	if user, err := accounts.GetUserByUUID(userUUID); err == nil && user.TwoFactor != "" {
		api.RespondError(c, http.StatusConflict, accounts.Err2FAAlreadyEnabled.Error())
		return
	}
	if limited, retryAfter := accounts.Check2FARateLimit(userUUID, c.ClientIP()); limited {
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		api.RespondError(c, http.StatusTooManyRequests, fmt.Sprintf("Too many failed 2FA attempts. Try again in %d seconds.", retryAfter))
		return
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(code, " ", ""), "-", "")
	if !totp.Validate(normalized, secret) {
		accounts.Record2FAFailure(userUUID, c.ClientIP())
		api.RespondError(c, http.StatusBadRequest, "Invalid 2FA code")
		return
	}
	codes, err := accounts.Enable2FaWithRecoveryCodes(userUUID, secret, 0)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to enable 2FA: "+err.Error())
		return
	}
	accounts.Reset2FARateLimit(userUUID)
	if session := currentSessionToken(c); session != "" {
		accounts.GrantStepUp(session, userUUID, c.ClientIP())
	}
	set2FASecretCookie(c, "", -1)
	auditlog.Log(c.ClientIP(), userUUID, "2FA enabled: user="+auditlog.FormatUserUUID(userUUID), "warn")

	api.RespondSuccessMessage(c, "2FA enabled successfully", gin.H{"recovery_codes": codes})
}

func Verify2FAStepUp(c *gin.Context) {
	userUUID := c.GetString("uuid")
	if userUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	user, err := accounts.GetUserByUUID(userUUID)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to load user: "+err.Error())
		return
	}
	if user.TwoFactor == "" {
		api.RespondSuccess(c, gin.H{"verified": true})
		return
	}

	var req struct {
		Code  string `json:"code"`
		TwoFa string `json:"2fa_code"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		code = strings.TrimSpace(req.TwoFa)
	}
	if code == "" {
		code = strings.TrimSpace(c.GetHeader("X-2FA-Code"))
	}
	if code == "" {
		api.RespondError(c, http.StatusBadRequest, "2FA code is required")
		return
	}

	res, err := accounts.Verify2FaWithOptions(userUUID, code, accounts.Verify2FAOptions{
		CheckRateLimit: true,
		ClientIP:       c.ClientIP(),
	})
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to verify 2FA: "+err.Error())
		return
	}
	if res.RateLimited {
		c.Header("Retry-After", strconv.Itoa(res.RetryAfterSeconds))
		api.RespondError(c, http.StatusTooManyRequests, fmt.Sprintf("Too many failed 2FA attempts. Try again in %d seconds.", res.RetryAfterSeconds))
		return
	}
	if !res.Valid {
		api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
		return
	}

	session := currentSessionToken(c)
	expiresAt := accounts.GrantStepUp(session, userUUID, c.ClientIP())
	resp := gin.H{"verified": true}
	if !expiresAt.IsZero() {
		resp["step_up_expires_at"] = expiresAt
	}
	api.RespondSuccess(c, resp)
}

func Revoke2FAStepUp(c *gin.Context) {
	if session := currentSessionToken(c); session != "" {
		accounts.RevokeStepUpBySession(session)
	}
	api.RespondSuccess(c, gin.H{"verified": false})
}

func Regenerate2FARecoveryCodes(c *gin.Context) {
	userUUID := c.GetString("uuid")
	codes, err := accounts.RegenerateRecoveryCodes(userUUID)
	if err != nil {
		if errors.Is(err, accounts.Err2FANotEnabled) {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		api.RespondError(c, http.StatusInternalServerError, "Failed to regenerate recovery codes: "+err.Error())
		return
	}
	auditlog.Log(c.ClientIP(), userUUID, "2FA recovery codes regenerated: user="+auditlog.FormatUserUUID(userUUID), "warn")
	api.RespondSuccessMessage(c, "Recovery codes regenerated", gin.H{"recovery_codes": codes})
}

func Disable2FA(c *gin.Context) {
	userUUID := c.GetString("uuid")
	if err := accounts.Disable2Fa(userUUID); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to disable 2FA: "+err.Error())
		return
	}
	if session := currentSessionToken(c); session != "" {
		_ = accounts.DeleteOtherSessions(userUUID, session)
	}
	method := c.GetString("sensitive_2fa_method")
	msg := "2FA disabled: user=" + auditlog.FormatUserUUID(userUUID)
	if method != "" {
		msg += ", method=" + method
	}
	auditlog.Log(c.ClientIP(), userUUID, msg, "warn")
	api.RespondSuccess(c, "")
}
