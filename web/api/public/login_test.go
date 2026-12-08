package public

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
)

func TestLogin(t *testing.T) {
	// 设置测试模式
	gin.SetMode(gin.TestMode)
	accounts.CreateAccount("testuser", "correctpassword")
	tests := []struct {
		name           string
		requestBody    LoginRequest
		expectedStatus int
		expectedBody   map[string]interface{}
	}{
		{
			name: "成功登录",
			requestBody: LoginRequest{
				Username: "testuser",
				Password: "correctpassword",
			},
			expectedStatus: http.StatusOK,
		},
		{
			name: "无效的请求体",
			requestBody: LoginRequest{
				Username: "",
				Password: "",
			},
			expectedStatus: http.StatusBadRequest,
			expectedBody: map[string]interface{}{
				"status":  "error",
				"message": "Invalid request body: Username and password are required",
			},
		},
		{
			name: "错误的凭据",
			requestBody: LoginRequest{
				Username: "wronguser",
				Password: "wrongpassword",
			},
			expectedStatus: http.StatusUnauthorized,
			expectedBody: map[string]interface{}{
				"status":  "error",
				"message": "Invalid credentials",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 创建测试路由
			router := gin.New()
			router.POST("/login", Login)

			// 创建测试请求
			jsonBody, _ := json.Marshal(tt.requestBody)
			req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")

			// 创建响应记录器
			w := httptest.NewRecorder()

			// 执行请求
			router.ServeHTTP(w, req)

			// 断言状态码
			assert.Equal(t, tt.expectedStatus, w.Code)

			// 解析响应体
			var response map[string]interface{}
			err := json.Unmarshal(w.Body.Bytes(), &response)
			assert.NoError(t, err)

			// 断言响应体
			if tt.expectedStatus == http.StatusOK {
				// 对于成功的情况，我们只检查响应结构，不检查具体的 session token
				assert.Equal(t, "success", response["status"])
				assert.Equal(t, "", response["message"])
				data, ok := response["data"].(map[string]interface{})
				assert.True(t, ok)
				setCookie, ok := data["set-cookie"].(map[string]interface{})
				assert.True(t, ok)
				assert.NotEmpty(t, setCookie["session_token"])
				assert.Contains(t, strings.Join(w.Header().Values("Set-Cookie"), "\n"), "session_token=")
			} else {
				assert.Equal(t, tt.expectedBody, response)
			}
		})
	}
	// 清除测试数据
	accounts.DeleteAccountByUsername("testuser")
	accounts.DeleteAllSessions()
}

func TestSessionCookieSecureFollowsRequestScheme(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name       string
		requestURL string
		wantSecure bool
	}{
		{
			name:       "http",
			requestURL: "http://example.test/login",
		},
		{
			name:       "https",
			requestURL: "https://example.test/login",
			wantSecure: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, tt.requestURL, nil)

			setSessionCookie(c, "test-session", sessionCookieMaxAge)

			setCookie := strings.Join(w.Header().Values("Set-Cookie"), "\n")
			if tt.wantSecure {
				assert.Contains(t, setCookie, "Secure")
			} else {
				assert.NotContains(t, setCookie, "Secure")
			}
		})
	}
}

func TestLoginWith2FAAndRecoveryCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user, err := accounts.CreateAccount("2fa-login-user", "Strong-password1")
	assert.NoError(t, err)
	t.Cleanup(func() {
		_ = accounts.DeleteAccountByUsername("2fa-login-user")
		_ = accounts.DeleteAllSessions()
	})

	setup, err := accounts.Start2FASetup(user.UUID)
	assert.NoError(t, err)
	code, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	assert.NoError(t, err)
	recoveryCodes, err := accounts.Confirm2FASetup(user.UUID, setup.SetupToken, code)
	assert.NoError(t, err)

	router := gin.New()
	router.POST("/login", Login)

	doLogin := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// Step 1: password only -> 401 with requires_2fa=true
	w1 := doLogin(map[string]any{"username": "2fa-login-user", "password": "Strong-password1"})
	assert.Equal(t, http.StatusUnauthorized, w1.Code)
	var body1 map[string]any
	assert.NoError(t, json.Unmarshal(w1.Body.Bytes(), &body1))
	assert.Equal(t, "2FA code is required", body1["message"])
	assert.Equal(t, true, body1["requires_2fa"])

	// Step 2: replaying the exact setup TOTP code in the same step fails
	wReplay := doLogin(map[string]any{"username": "2fa-login-user", "password": "Strong-password1", "2fa_code": code})
	assert.Equal(t, http.StatusUnauthorized, wReplay.Code)

	// Step 3: recovery code succeeds and returns remaining count
	wRec := doLogin(map[string]any{"username": "2fa-login-user", "password": "Strong-password1", "recovery_code": recoveryCodes[0]})
	assert.Equal(t, http.StatusOK, wRec.Code)
	var bodyRec map[string]any
	assert.NoError(t, json.Unmarshal(wRec.Body.Bytes(), &bodyRec))
	dataRec := bodyRec["data"].(map[string]any)
	assert.Equal(t, true, dataRec["recovery_code_used"])
	assert.Equal(t, float64(len(recoveryCodes)-1), dataRec["recovery_codes_remaining"])
}

func TestLoginRateLimiting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	accounts.ResetAllSecurityRateLimits()
	_, err := accounts.CreateAccount("ratelimit-user", "Correct-Password1")
	assert.NoError(t, err)
	t.Cleanup(func() {
		accounts.ResetAllSecurityRateLimits()
		_ = accounts.DeleteAccountByUsername("ratelimit-user")
		_ = accounts.DeleteAllSessions()
	})

	router := gin.New()
	router.POST("/login", Login)

	doReq := func(password string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{
			"username": "ratelimit-user",
			"password": password,
		})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.42:34567"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 8; i++ {
		w := doReq("wrong-password")
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}

	// 9th attempt must be blocked with 429 + Retry-After even with the right password
	blocked := doReq("Correct-Password1")
	assert.Equal(t, http.StatusTooManyRequests, blocked.Code)
	assert.NotEmpty(t, blocked.Header().Get("Retry-After"))
}
