package accounts

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"gorm.io/gorm"
)

var (
	TwoFactorIssuer = "Komari Monitor"

	Err2FAAlreadyEnabled = errors.New("2FA is already enabled")
	Err2FANotEnabled     = errors.New("2FA is not enabled")
	Err2FASetupInvalid   = errors.New("2FA setup session expired or invalid")
	Err2FACodeInvalid    = errors.New("Invalid 2FA code")
)

const (
	pending2FASetupTTL    = 10 * time.Minute
	recoveryCodeCount     = 10
	recoveryCodeAlphabet  = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	max2FAFailedAttempts  = 5
	twoFARateLimitWindow  = 5 * time.Minute
)

type TwoFactorSetupResult struct {
	SetupToken  string    `json:"setup_token"`
	Secret      string    `json:"secret"`
	ManualKey   string    `json:"manual_key"`
	OTPAuthURL  string    `json:"otpauth_url"`
	QRCode      string    `json:"qr_code"`
	Issuer      string    `json:"issuer"`
	AccountName string    `json:"account_name"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type TwoFactorStatus struct {
	Enabled                bool       `json:"enabled"`
	Method                 string     `json:"method,omitempty"`
	EnabledAt              *time.Time `json:"enabled_at,omitempty"`
	LastUsedAt             *time.Time `json:"last_used_at,omitempty"`
	RecoveryCodesTotal     int64      `json:"recovery_codes_total"`
	RecoveryCodesRemaining int64      `json:"recovery_codes_remaining"`
	Issuer                 string     `json:"issuer"`
	AccountName            string     `json:"account_name"`
	StepUpExpiresAt        *time.Time `json:"step_up_expires_at,omitempty"`
}

type Verify2FAOptions struct {
	AllowRecoveryCode bool
	PreventReplay     bool
	CheckRateLimit    bool
	ClientIP          string
}

type Verify2FAResult struct {
	Valid             bool
	Method            string // "totp" | "recovery_code"
	RecoveryRemaining int
	Replayed          bool
	RateLimited       bool
	RetryAfterSeconds int
}

type pending2FASetup struct {
	UserUUID       string
	Secret         string
	ExpiresAt      time.Time
	FailedAttempts int
}

var (
	pendingSetupMu   sync.Mutex
	pending2FASetups = map[string]pending2FASetup{}
)

func resolveTwoFactorIssuer() string {
	if dbcore.GetDBInstanceIfInitialized() != nil {
		if siteName, err := config.GetAs[string](config.SitenameKey, ""); err == nil {
			if trimmed := strings.TrimSpace(siteName); trimmed != "" {
				return trimmed
			}
		}
	}
	return "Komari"
}

func formatManualSecret(secret string) string {
	clean := strings.TrimSpace(strings.ToUpper(secret))
	if len(clean) <= 4 {
		return clean
	}
	var b strings.Builder
	for i := 0; i < len(clean); i++ {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteByte(clean[i])
	}
	return b.String()
}

func normalizeTOTPCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range code {
		if unicode.IsSpace(r) || r == '-' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func normalizeRecoveryCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		if unicode.IsSpace(r) || r == '-' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func validateTOTPWithStep(code, secret string, now time.Time) (int64, bool) {
	normalized := normalizeTOTPCode(code)
	if len(normalized) != 6 || !isAllDigits(normalized) || secret == "" {
		return 0, false
	}
	baseStep := now.UTC().Unix() / 30
	opts := totp.ValidateOpts{
		Period:    30,
		Skew:      1,
		Digits:    otp.DigitsSix,
		Algorithm: otp.AlgorithmSHA1,
	}
	for _, offset := range []int64{0, -1, 1} {
		step := baseStep + offset
		t := time.Unix(step*30, 0).UTC()
		expected, err := totp.GenerateCodeCustom(secret, t, opts)
		if err != nil {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(normalized), []byte(expected)) == 1 {
			return step, true
		}
	}
	return 0, false
}

func randomRecoveryCode() (string, error) {
	const n = len(recoveryCodeAlphabet)
	const threshold = 256 - (256 % n)
	raw := make([]byte, 0, 8)
	buf := make([]byte, 16)
	for len(raw) < 8 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) < threshold {
				raw = append(raw, recoveryCodeAlphabet[int(b)%n])
				if len(raw) == 8 {
					break
				}
			}
		}
	}
	return string(raw[:4]) + "-" + string(raw[4:]), nil
}

func hashRecoveryCode(salt, normalizedCode string) string {
	sum := sha256.Sum256([]byte(salt + ":" + normalizedCode))
	return hex.EncodeToString(sum[:])
}

func GenerateRecoveryCodesForUser(tx *gorm.DB, userUUID string) ([]string, error) {
	if err := tx.Where("user_uuid = ?", userUUID).Delete(&models.TwoFactorRecoveryCode{}).Error; err != nil {
		return nil, err
	}
	codes := make([]string, 0, recoveryCodeCount)
	rows := make([]models.TwoFactorRecoveryCode, 0, recoveryCodeCount)
	for i := 0; i < recoveryCodeCount; i++ {
		formatted, err := randomRecoveryCode()
		if err != nil {
			return nil, err
		}
		salt := utils.GenerateRandomString(16)
		rows = append(rows, models.TwoFactorRecoveryCode{
			UserUUID: userUUID,
			Salt:     salt,
			CodeHash: hashRecoveryCode(salt, normalizeRecoveryCode(formatted)),
		})
		codes = append(codes, formatted)
	}
	if err := tx.Create(&rows).Error; err != nil {
		return nil, err
	}
	return codes, nil
}

func clearPendingSetupForUserLocked(userUUID string, now time.Time) {
	for tok, entry := range pending2FASetups {
		if entry.UserUUID == userUUID || now.After(entry.ExpiresAt) {
			delete(pending2FASetups, tok)
		}
	}
}

func Generate2Fa() (string, image.Image, error) {
	otpKey, err := totp.Generate(totp.GenerateOpts{
		Issuer:      TwoFactorIssuer,
		AccountName: "komari",
	})
	if err != nil {
		return "", nil, err
	}
	img, err := otpKey.Image(250, 250)
	if err != nil {
		return "", nil, err
	}
	return otpKey.Secret(), img, nil
}

func Generate2FaForUser(userUUID string) (string, image.Image, error) {
	user, err := GetUserByUUID(userUUID)
	if err != nil {
		return "", nil, err
	}
	issuer := resolveTwoFactorIssuer()
	accountName := strings.TrimSpace(user.Username)
	if accountName == "" {
		accountName = "komari"
	}
	otpKey, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: accountName,
	})
	if err != nil {
		return "", nil, err
	}
	img, err := otpKey.Image(250, 250)
	if err != nil {
		return "", nil, err
	}
	return otpKey.Secret(), img, nil
}

func Start2FASetup(userUUID string) (*TwoFactorSetupResult, error) {
	user, err := GetUserByUUID(userUUID)
	if err != nil {
		return nil, err
	}
	if user.TwoFactor != "" {
		return nil, Err2FAAlreadyEnabled
	}

	issuer := resolveTwoFactorIssuer()
	accountName := strings.TrimSpace(user.Username)
	if accountName == "" {
		accountName = "komari"
	}

	otpKey, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: accountName,
	})
	if err != nil {
		return nil, err
	}
	img, err := otpKey.Image(240, 240)
	if err != nil {
		return nil, err
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	expiresAt := now.Add(pending2FASetupTTL)
	setupToken := utils.GenerateRandomString(32)

	pendingSetupMu.Lock()
	clearPendingSetupForUserLocked(userUUID, now)
	pending2FASetups[setupToken] = pending2FASetup{
		UserUUID:  userUUID,
		Secret:    otpKey.Secret(),
		ExpiresAt: expiresAt,
	}
	pendingSetupMu.Unlock()

	return &TwoFactorSetupResult{
		SetupToken:  setupToken,
		Secret:      otpKey.Secret(),
		ManualKey:   formatManualSecret(otpKey.Secret()),
		OTPAuthURL:  otpKey.URL(),
		QRCode:      "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBuf.Bytes()),
		Issuer:      issuer,
		AccountName: accountName,
		ExpiresAt:   expiresAt,
	}, nil
}

func Confirm2FASetup(userUUID, setupToken, code string) ([]string, error) {
	now := time.Now().UTC()
	pendingSetupMu.Lock()
	for tok, entry := range pending2FASetups {
		if now.After(entry.ExpiresAt) {
			delete(pending2FASetups, tok)
		}
	}
	entry, ok := pending2FASetups[setupToken]
	pendingSetupMu.Unlock()

	if !ok || entry.UserUUID != userUUID || now.After(entry.ExpiresAt) {
		return nil, Err2FASetupInvalid
	}

	user, err := GetUserByUUID(userUUID)
	if err != nil {
		return nil, err
	}
	if user.TwoFactor != "" {
		return nil, Err2FAAlreadyEnabled
	}

	step, valid := validateTOTPWithStep(code, entry.Secret, now)
	if !valid {
		pendingSetupMu.Lock()
		if cur, stillExists := pending2FASetups[setupToken]; stillExists {
			cur.FailedAttempts++
			if cur.FailedAttempts >= max2FAFailedAttempts {
				delete(pending2FASetups, setupToken)
				pendingSetupMu.Unlock()
				return nil, Err2FASetupInvalid
			}
			pending2FASetups[setupToken] = cur
		}
		pendingSetupMu.Unlock()
		return nil, Err2FACodeInvalid
	}

	codes, err := enable2FAInTransaction(userUUID, entry.Secret, step, true)
	if err != nil {
		return nil, err
	}

	pendingSetupMu.Lock()
	delete(pending2FASetups, setupToken)
	pendingSetupMu.Unlock()
	Reset2FARateLimit(userUUID)

	return codes, nil
}

func enable2FAInTransaction(userUUID, secret string, initialStep int64, rejectIfEnabled bool) ([]string, error) {
	db := dbcore.GetDBInstance()
	now := time.Now().UTC()
	var codes []string

	err := db.Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("uuid = ?", userUUID).First(&user).Error; err != nil {
			return err
		}
		if rejectIfEnabled && user.TwoFactor != "" {
			return Err2FAAlreadyEnabled
		}
		updates := map[string]any{
			"two_factor":            secret,
			"two_factor_enabled_at": &now,
			"two_factor_last_step":  initialStep,
		}
		if initialStep > 0 {
			updates["two_factor_last_used_at"] = &now
		}
		if err := tx.Model(&models.User{}).Where("uuid = ?", userUUID).Updates(updates).Error; err != nil {
			return err
		}
		var err error
		codes, err = GenerateRecoveryCodesForUser(tx, userUUID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

func Enable2FaWithRecoveryCodes(uuid, secret string, initialStep int64) ([]string, error) {
	return enable2FAInTransaction(uuid, secret, initialStep, false)
}

func Enable2Fa(uuid, secret string) error {
	_, err := enable2FAInTransaction(uuid, secret, 0, false)
	return err
}

func RegenerateRecoveryCodes(userUUID string) ([]string, error) {
	db := dbcore.GetDBInstance()
	var codes []string
	err := db.Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("uuid = ?", userUUID).First(&user).Error; err != nil {
			return err
		}
		if user.TwoFactor == "" {
			return Err2FANotEnabled
		}
		var err error
		codes, err = GenerateRecoveryCodesForUser(tx, userUUID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

func Get2FAStatus(userUUID string) (*TwoFactorStatus, error) {
	db := dbcore.GetDBInstance()
	var user models.User
	if err := db.Where("uuid = ?", userUUID).First(&user).Error; err != nil {
		return nil, err
	}
	var total, remaining int64
	if err := db.Model(&models.TwoFactorRecoveryCode{}).Where("user_uuid = ?", userUUID).Count(&total).Error; err != nil {
		return nil, err
	}
	if err := db.Model(&models.TwoFactorRecoveryCode{}).Where("user_uuid = ? AND used_at IS NULL", userUUID).Count(&remaining).Error; err != nil {
		return nil, err
	}

	enabled := user.TwoFactor != ""
	method := ""
	if enabled {
		method = "totp"
	}
	accountName := strings.TrimSpace(user.Username)
	if accountName == "" {
		accountName = "komari"
	}
	return &TwoFactorStatus{
		Enabled:                enabled,
		Method:                 method,
		EnabledAt:              user.TwoFactorEnabledAt,
		LastUsedAt:             user.TwoFactorLastUsedAt,
		RecoveryCodesTotal:     total,
		RecoveryCodesRemaining: remaining,
		Issuer:                 resolveTwoFactorIssuer(),
		AccountName:            accountName,
	}, nil
}

func Verify2FaWithOptions(userUUID, code string, opts Verify2FAOptions) (*Verify2FAResult, error) {
	db := dbcore.GetDBInstance()
	var user models.User
	if err := db.Where("uuid = ?", userUUID).First(&user).Error; err != nil {
		return nil, err
	}
	if user.TwoFactor == "" {
		return &Verify2FAResult{Valid: false}, nil
	}

	now := time.Now().UTC()
	if opts.CheckRateLimit {
		if limited, retryAfter := Check2FARateLimit(userUUID, opts.ClientIP); limited {
			return &Verify2FAResult{
				Valid:             false,
				RateLimited:       true,
				RetryAfterSeconds: retryAfter,
			}, nil
		}
	}

	normalizedTOTP := normalizeTOTPCode(code)
	if len(normalizedTOTP) == 6 && isAllDigits(normalizedTOTP) {
		if step, ok := validateTOTPWithStep(normalizedTOTP, user.TwoFactor, now); ok {
			if opts.PreventReplay && step <= user.TwoFactorLastStep {
				return &Verify2FAResult{Valid: false, Replayed: true}, nil
			}
			updates := map[string]any{
				"two_factor_last_used_at": &now,
			}
			if step > user.TwoFactorLastStep {
				updates["two_factor_last_step"] = step
			}
			_ = db.Model(&models.User{}).Where("uuid = ?", userUUID).Updates(updates).Error
			if opts.CheckRateLimit {
				Reset2FARateLimit(userUUID)
			}
			return &Verify2FAResult{
				Valid:  true,
				Method: "totp",
			}, nil
		}
	}

	if opts.AllowRecoveryCode {
		normalizedRecovery := normalizeRecoveryCode(code)
		if len(normalizedRecovery) == 8 {
			var rows []models.TwoFactorRecoveryCode
			if err := db.Where("user_uuid = ? AND used_at IS NULL", userUUID).Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, rc := range rows {
				expected := hashRecoveryCode(rc.Salt, normalizedRecovery)
				if subtle.ConstantTimeCompare([]byte(expected), []byte(rc.CodeHash)) == 1 {
					res := db.Model(&models.TwoFactorRecoveryCode{}).
						Where("id = ? AND used_at IS NULL", rc.ID).
						Update("used_at", &now)
					if res.Error != nil {
						return nil, res.Error
					}
					if res.RowsAffected == 1 {
						_ = db.Model(&models.User{}).Where("uuid = ?", userUUID).Update("two_factor_last_used_at", &now).Error
						var remaining int64
						_ = db.Model(&models.TwoFactorRecoveryCode{}).Where("user_uuid = ? AND used_at IS NULL", userUUID).Count(&remaining).Error
						if opts.CheckRateLimit {
							Reset2FARateLimit(userUUID)
						}
						return &Verify2FAResult{
							Valid:             true,
							Method:            "recovery_code",
							RecoveryRemaining: int(remaining),
						}, nil
					}
				}
			}
		}
	}

	if opts.CheckRateLimit {
		Record2FAFailure(userUUID, opts.ClientIP)
	}
	return &Verify2FAResult{Valid: false}, nil
}

func Verify2Fa(uuid, code string) (bool, error) {
	res, err := Verify2FaWithOptions(uuid, code, Verify2FAOptions{})
	if err != nil {
		return false, err
	}
	return res.Valid, nil
}

func Disable2Fa(uuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.User{}).Where("uuid = ?", uuid).Updates(map[string]any{
			"two_factor":              "",
			"two_factor_enabled_at":   nil,
			"two_factor_last_used_at": nil,
			"two_factor_last_step":    0,
		}).Error; err != nil {
			return err
		}
		return tx.Where("user_uuid = ?", uuid).Delete(&models.TwoFactorRecoveryCode{}).Error
	})
	if err != nil {
		return err
	}

	pendingSetupMu.Lock()
	clearPendingSetupForUserLocked(uuid, time.Now().UTC())
	pendingSetupMu.Unlock()
	Reset2FARateLimit(uuid)
	RevokeStepUpByUser(uuid)
	return nil
}
