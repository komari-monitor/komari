package accounts

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/pquerna/otp/totp"
)

func TestLoginRateLimitAndReset(t *testing.T) {
	resetAccountsState(t)

	const username = "BruteTarget"
	const ip = "198.51.100.20"
	const altIP = "203.0.113.99"

	// 8 failures for same account+IP trigger lock
	for i := 0; i < 8; i++ {
		if limited, _ := CheckLoginRateLimit(username, ip); limited {
			t.Fatalf("unexpected limit before attempt %d", i+1)
		}
		RecordLoginFailure(username, ip)
	}
	if limited, retryAfter := CheckLoginRateLimit("  brutetarget ", ip); !limited || retryAfter <= 0 {
		t.Fatalf("expected account+IP lock, got limited=%v retry=%d", limited, retryAfter)
	}
	// Another IP is not immediately locked on the account until global threshold (20)
	if limited, _ := CheckLoginRateLimit(username, altIP); limited {
		t.Fatal("different IP should not be locked after 8 attempts")
	}

	// Resetting after login clears account+IP and global lock
	ResetLoginRateLimit(username, ip)
	if limited, _ := CheckLoginRateLimit(username, ip); limited {
		t.Fatal("expected login rate limit reset after successful login")
	}

	// 20 failures from same IP across distinct usernames trigger IP-level lock
	for i := 0; i < 20; i++ {
		RecordLoginFailure("user-"+string(rune('a'+i)), ip)
	}
	if limited, retryAfter := CheckLoginRateLimit("someone-else", ip); !limited || retryAfter <= 0 {
		t.Fatalf("expected per-IP lock after 20 failures, got limited=%v retry=%d", limited, retryAfter)
	}
}

func TestConfirm2FASetupInvalidatesAfterMaxFailedAttempts(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("setup-bruteforce", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	setup, err := Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}

	for i := 0; i < max2FAFailedAttempts-1; i++ {
		_, err := Confirm2FASetup(user.UUID, setup.SetupToken, "000000")
		if !errors.Is(err, Err2FACodeInvalid) {
			t.Fatalf("attempt %d err = %v, want Err2FACodeInvalid", i+1, err)
		}
	}

	// 5th failed attempt invalidates the setup token
	_, err = Confirm2FASetup(user.UUID, setup.SetupToken, "000000")
	if !errors.Is(err, Err2FASetupInvalid) {
		t.Fatalf("5th failed attempt err = %v, want Err2FASetupInvalid", err)
	}

	// Even a valid code with that invalidated setup token is rejected
	validCode, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	if _, err := Confirm2FASetup(user.UUID, setup.SetupToken, validCode); !errors.Is(err, Err2FASetupInvalid) {
		t.Fatalf("valid code after invalidation err = %v, want Err2FASetupInvalid", err)
	}
}

func TestStepUpGrantIPBindingAndRevocation(t *testing.T) {
	resetAccountsState(t)

	exp := GrantStepUp("sess-1", "user-1", "192.0.2.10:4444")
	if exp.IsZero() {
		t.Fatal("expected non-zero step-up expiration")
	}
	if gotExp, ok := GetStepUpExpiry("sess-1", "user-1", "192.0.2.10"); !ok || gotExp.IsZero() {
		t.Fatalf("expected valid step-up for same IP, got ok=%v", ok)
	}
	if _, ok := GetStepUpExpiry("sess-1", "user-1", "::ffff:192.0.2.10"); !ok {
		t.Fatal("expected IPv4-mapped IPv6 address to match normalized IP")
	}
	if _, ok := GetStepUpExpiry("sess-1", "user-1", "198.51.100.77"); ok {
		t.Fatal("expected mismatching IP to be rejected")
	}
	if _, ok := GetStepUpExpiry("sess-1", "other-user", "192.0.2.10"); ok {
		t.Fatal("expected mismatching user UUID to be rejected")
	}

	RevokeStepUpBySession("sess-1")
	if _, ok := GetStepUpExpiry("sess-1", "user-1", "192.0.2.10"); ok {
		t.Fatal("expected revoked session step-up to fail")
	}

	GrantStepUp("sess-a", "user-2", "192.0.2.1")
	GrantStepUp("sess-b", "user-2", "192.0.2.1")
	RevokeOtherStepUpsForUser("user-2", "sess-a")
	if _, ok := GetStepUpExpiry("sess-a", "user-2", "192.0.2.1"); !ok {
		t.Fatal("kept session step-up should still exist")
	}
	if _, ok := GetStepUpExpiry("sess-b", "user-2", "192.0.2.1"); ok {
		t.Fatal("other session step-up should have been revoked")
	}
}

func TestAPIKeyRateLimitAndRejectionAuditThrottling(t *testing.T) {
	resetAccountsState(t)
	db := dbcore.GetDBInstance()
	_ = db.Where("1 = 1").Delete(&models.Log{}).Error

	user, err := CreateAccount("apikey-guard", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	created, rawSecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID:   user.UUID,
		Name:       "Allowed IP Key",
		Scopes:     []string{rpc.ScopeNodesRead},
		AllowedIPs: []string{"10.0.0.1"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	const attackerIP = "203.0.113.200"
	// Rejected by IP allowlist twice: audit log should be deduplicated to 1 entry
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, attackerIP, true); ok {
		t.Fatal("expected IP-denied API key rejection")
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, attackerIP, true); ok {
		t.Fatal("expected second IP-denied API key rejection")
	}

	var logs []models.Log
	if err := db.Where("uuid = ?", created.ID).Find(&logs).Error; err != nil {
		t.Fatalf("query audit logs: %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0].Message, "reason=ip_denied") {
		t.Fatalf("expected 1 throttled ip_denied audit log, got %d: %+v", len(logs), logs)
	}

	// Exhaust API key IP rate limit (28 more failures -> total 30)
	for i := 0; i < 28; i++ {
		AuthenticateAPIKey("Bearer kmk_invalidtoken000000000000000000", attackerIP, false)
	}
	if limited, _ := CheckAPIKeyRateLimit(attackerIP); !limited {
		t.Fatal("expected attacker IP to be rate limited after 30 failed API key attempts")
	}

	// Even a valid key from that rate-limited IP is blocked until reset
	if err := db.Model(&models.APIKey{}).Where("id = ?", created.ID).Update("allowed_ips", models.StringArray{}).Error; err != nil {
		t.Fatalf("clear allowed_ips: %v", err)
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, attackerIP, true); ok {
		t.Fatal("expected rate-limited IP to be rejected before auth succeeds")
	}
}

func TestMCPOAuthTokensDoNotPolluteAPIKeyRateLimit(t *testing.T) {
	resetAccountsState(t)
	db := dbcore.GetDBInstance()
	_ = db.Where("1 = 1").Delete(&models.Log{}).Error

	user, err := CreateAccount("oauth-guard", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	_, apiKeySecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Regular API Key",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	_, accessToken, _, err := CreateMCPOAuthGrant(CreateMCPOAuthGrantInput{
		ClientID:   "kmc_guardclient",
		ClientName: "Guard Client",
		UserUUID:   user.UUID,
		Resource:   "https://panel.test/api/mcp",
		Scopes:     []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("CreateMCPOAuthGrant: %v", err)
	}

	const clientIP = "198.51.100.77"
	// AuthenticateAPIKey must skip kmo_at_ tokens without counting failures.
	for i := 0; i < 40; i++ {
		if _, ok := AuthenticateAPIKey("Bearer "+accessToken, clientIP, true); ok {
			t.Fatal("expected AuthenticateAPIKey to reject MCP OAuth token")
		}
		if _, ok := AuthenticateAPIKey("Bearer  "+accessToken, clientIP, false); ok {
			t.Fatal("expected AuthenticateAPIKey to reject whitespace-padded MCP OAuth token")
		}
	}
	if limited, _ := CheckAPIKeyRateLimit(clientIP); limited {
		t.Fatal("MCP OAuth tokens must not trigger apiKeyIPLimiter")
	}
	if limited, _ := CheckMCPOAuthRateLimit(clientIP); limited {
		t.Fatal("skipped kmo_at_ lookups in AuthenticateAPIKey must not trigger mcpOAuthIPLimiter")
	}

	// Valid lowercase "bearer " scheme succeeds for MCP OAuth.
	if res, retryAfter, err := AuthenticateMCPOAuthAccessTokenChecked("bearer "+accessToken, clientIP, "https://panel.test/api/mcp", false); err != nil || retryAfter != 0 || res == nil {
		t.Fatalf("lowercase bearer auth failed: res=%+v retryAfter=%d err=%v", res, retryAfter, err)
	}

	// Invalid MCP OAuth tokens only trip mcpOAuthIPLimiter, not apiKeyIPLimiter.
	const noisyIP = "203.0.113.201"
	for i := 0; i < 30; i++ {
		if _, _, err := AuthenticateMCPOAuthAccessTokenChecked("Bearer kmo_at_invalidtoken000000000000000000", noisyIP, "https://panel.test/api/mcp", true); !errors.Is(err, ErrMCPOAuthInvalidGrant) {
			t.Fatalf("attempt %d err = %v, want ErrMCPOAuthInvalidGrant", i+1, err)
		}
	}
	if _, retryAfter, err := AuthenticateMCPOAuthAccessTokenChecked("Bearer "+accessToken, noisyIP, "https://panel.test/api/mcp", true); !errors.Is(err, ErrMCPOAuthRateLimited) || retryAfter <= 0 {
		t.Fatalf("expected ErrMCPOAuthRateLimited with positive retryAfter, got retryAfter=%d err=%v", retryAfter, err)
	}
	// Second rate-limited call should stay throttled in audit log.
	_, _, _ = AuthenticateMCPOAuthAccessTokenChecked("Bearer "+accessToken, noisyIP, "https://panel.test/api/mcp", true)

	var logs []models.Log
	if err := db.Where("uuid = ?", "mcp_oauth_ratelimit").Find(&logs).Error; err != nil {
		t.Fatalf("query rate limit audit logs: %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0].Message, "rate-limited") {
		t.Fatalf("expected 1 throttled rate-limited audit log, got %d: %+v", len(logs), logs)
	}

	if limited, _ := CheckAPIKeyRateLimit(noisyIP); limited {
		t.Fatal("mcpOAuthIPLimiter must stay decoupled from apiKeyIPLimiter")
	}
	if _, ok := AuthenticateAPIKey("Bearer "+apiKeySecret, noisyIP, false); !ok {
		t.Fatal("valid regular API key must not be blocked by mcpOAuthIPLimiter")
	}
}
