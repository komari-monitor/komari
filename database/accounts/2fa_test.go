package accounts

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

var recoveryCodePattern = regexp.MustCompile(`^[23456789ABCDEFGHJKLMNPQRSTUVWXYZ]{4}-[23456789ABCDEFGHJKLMNPQRSTUVWXYZ]{4}$`)

func TestTwoFactorSetupConfirmAndStatus(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("totp-alice", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	setup, err := Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}
	if setup.SetupToken == "" || setup.Secret == "" || setup.ManualKey == "" || setup.OTPAuthURL == "" {
		t.Fatalf("Start2FASetup returned incomplete data: %+v", setup)
	}
	if !strings.HasPrefix(setup.QRCode, "data:image/png;base64,") {
		t.Fatalf("QRCode missing png data URI prefix: %q", setup.QRCode[:min(30, len(setup.QRCode))])
	}
	if setup.AccountName != "totp-alice" {
		t.Fatalf("AccountName = %q, want totp-alice", setup.AccountName)
	}

	// Wrong code must fail without consuming the setup token.
	if _, err := Confirm2FASetup(user.UUID, setup.SetupToken, "000000"); !errors.Is(err, Err2FACodeInvalid) {
		t.Fatalf("Confirm2FASetup wrong code err = %v, want Err2FACodeInvalid", err)
	}

	code, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	codes, err := Confirm2FASetup(user.UUID, setup.SetupToken, code)
	if err != nil {
		t.Fatalf("Confirm2FASetup valid code: %v", err)
	}
	if len(codes) != recoveryCodeCount {
		t.Fatalf("got %d recovery codes, want %d", len(codes), recoveryCodeCount)
	}
	for _, rc := range codes {
		if !recoveryCodePattern.MatchString(rc) {
			t.Fatalf("recovery code %q does not match expected format", rc)
		}
	}

	if _, err := Start2FASetup(user.UUID); !errors.Is(err, Err2FAAlreadyEnabled) {
		t.Fatalf("Start2FASetup when already enabled err = %v, want Err2FAAlreadyEnabled", err)
	}

	status, err := Get2FAStatus(user.UUID)
	if err != nil {
		t.Fatalf("Get2FAStatus: %v", err)
	}
	if !status.Enabled || status.Method != "totp" || status.EnabledAt == nil {
		t.Fatalf("unexpected 2FA status: %+v", status)
	}
	if status.RecoveryCodesTotal != recoveryCodeCount || status.RecoveryCodesRemaining != recoveryCodeCount {
		t.Fatalf("unexpected recovery counts: total=%d remaining=%d", status.RecoveryCodesTotal, status.RecoveryCodesRemaining)
	}
}

func TestTwoFactorReplayAndWhitespaceNormalization(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("totp-bob", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	secret, _, err := Generate2FaForUser(user.UUID)
	if err != nil {
		t.Fatalf("Generate2FaForUser: %v", err)
	}
	if err := Enable2Fa(user.UUID, secret); err != nil {
		t.Fatalf("Enable2Fa: %v", err)
	}

	code, err := totp.GenerateCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	spaced := code[:3] + " " + code[3:]

	first, err := Verify2FaWithOptions(user.UUID, spaced, Verify2FAOptions{PreventReplay: true})
	if err != nil || !first.Valid || first.Method != "totp" {
		t.Fatalf("first verify = %+v, %v; want valid totp", first, err)
	}

	second, err := Verify2FaWithOptions(user.UUID, code, Verify2FAOptions{PreventReplay: true})
	if err != nil || second.Valid || !second.Replayed {
		t.Fatalf("replayed verify = %+v, %v; want Replayed=true", second, err)
	}
}

func TestTwoFactorRecoveryCodesSingleUseAndRegenerate(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("totp-carol", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	setup, err := Start2FASetup(user.UUID)
	if err != nil {
		t.Fatalf("Start2FASetup: %v", err)
	}
	code, err := totp.GenerateCode(setup.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	codes, err := Confirm2FASetup(user.UUID, setup.SetupToken, code)
	if err != nil {
		t.Fatalf("Confirm2FASetup: %v", err)
	}

	// Lowercase without hyphen should still match.
	normalizedInput := strings.ToLower(strings.ReplaceAll(codes[0], "-", ""))
	res, err := Verify2FaWithOptions(user.UUID, normalizedInput, Verify2FAOptions{AllowRecoveryCode: true})
	if err != nil || !res.Valid || res.Method != "recovery_code" || res.RecoveryRemaining != recoveryCodeCount-1 {
		t.Fatalf("recovery code verify = %+v, %v", res, err)
	}

	// Reusing the same recovery code must fail.
	reuse, err := Verify2FaWithOptions(user.UUID, codes[0], Verify2FAOptions{AllowRecoveryCode: true})
	if err != nil || reuse.Valid {
		t.Fatalf("reused recovery code should fail: %+v, %v", reuse, err)
	}

	newCodes, err := RegenerateRecoveryCodes(user.UUID)
	if err != nil {
		t.Fatalf("RegenerateRecoveryCodes: %v", err)
	}
	if len(newCodes) != recoveryCodeCount {
		t.Fatalf("got %d regenerated codes", len(newCodes))
	}

	// Unused old code must no longer work after regeneration.
	oldRes, err := Verify2FaWithOptions(user.UUID, codes[1], Verify2FAOptions{AllowRecoveryCode: true})
	if err != nil || oldRes.Valid {
		t.Fatalf("old recovery code should be invalidated after regeneration: %+v, %v", oldRes, err)
	}

	status, err := Get2FAStatus(user.UUID)
	if err != nil {
		t.Fatalf("Get2FAStatus: %v", err)
	}
	if status.RecoveryCodesRemaining != recoveryCodeCount {
		t.Fatalf("RecoveryCodesRemaining = %d, want %d", status.RecoveryCodesRemaining, recoveryCodeCount)
	}
}

func TestTwoFactorBruteForceRateLimitAndDisable(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("totp-dave", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	secret, _, err := Generate2FaForUser(user.UUID)
	if err != nil {
		t.Fatalf("Generate2FaForUser: %v", err)
	}
	if err := Enable2Fa(user.UUID, secret); err != nil {
		t.Fatalf("Enable2Fa: %v", err)
	}
	Reset2FARateLimit(user.UUID)

	for i := 0; i < max2FAFailedAttempts; i++ {
		res, err := Verify2FaWithOptions(user.UUID, "000000", Verify2FAOptions{CheckRateLimit: true})
		if err != nil || res.Valid || res.RateLimited {
			t.Fatalf("attempt %d = %+v, %v; expected plain invalid", i+1, res, err)
		}
	}

	validCode, err := totp.GenerateCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	blocked, err := Verify2FaWithOptions(user.UUID, validCode, Verify2FAOptions{CheckRateLimit: true})
	if err != nil || blocked.Valid || !blocked.RateLimited || blocked.RetryAfterSeconds <= 0 {
		t.Fatalf("expected rate limit block, got %+v, %v", blocked, err)
	}

	Reset2FARateLimit(user.UUID)
	unblocked, err := Verify2FaWithOptions(user.UUID, validCode, Verify2FAOptions{CheckRateLimit: true})
	if err != nil || !unblocked.Valid {
		t.Fatalf("expected valid after rate limit reset, got %+v, %v", unblocked, err)
	}

	if err := Disable2Fa(user.UUID); err != nil {
		t.Fatalf("Disable2Fa: %v", err)
	}
	status, err := Get2FAStatus(user.UUID)
	if err != nil {
		t.Fatalf("Get2FAStatus after disable: %v", err)
	}
	if status.Enabled || status.RecoveryCodesTotal != 0 || status.RecoveryCodesRemaining != 0 {
		t.Fatalf("status after disable = %+v", status)
	}
}
