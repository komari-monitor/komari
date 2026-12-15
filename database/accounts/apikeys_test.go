package accounts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestAPIKeyLifecycleAndHashStorage(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("apikey-admin", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	created, rawSecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID:    user.UUID,
		Name:        "CI/CD Pipeline",
		Description: "Deploys agent updates",
		Scopes:      []string{rpc.ScopeNodesRead, rpc.ScopeTasksWrite},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if !strings.HasPrefix(rawSecret, "kmk_") {
		t.Fatalf("secret %q missing kmk_ prefix", rawSecret)
	}
	if created.KeyHash != HashAPIKey(rawSecret) {
		t.Fatalf("stored hash does not match SHA-256 of secret")
	}
	if created.KeyPrefix != rawSecret[:12] || created.KeyLast4 != rawSecret[len(rawSecret)-4:] {
		t.Fatalf("unexpected prefix/last4: %q / %q", created.KeyPrefix, created.KeyLast4)
	}

	authRes, ok := AuthenticateAPIKey("Bearer "+rawSecret, "192.0.2.10", true)
	if !ok || authRes.ID != created.ID || len(authRes.Scopes) != 2 {
		t.Fatalf("AuthenticateAPIKey = %+v, %v", authRes, ok)
	}
	if _, ok := AuthenticateAPIKey(rawSecret, "192.0.2.10", false); ok {
		t.Fatal("bare secret without Bearer prefix must not authenticate")
	}

	disabled := false
	if _, err := UpdateAPIKey(created.ID, UpdateAPIKeyInput{Enabled: &disabled}); err != nil {
		t.Fatalf("disable API key: %v", err)
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, "192.0.2.10", false); ok {
		t.Fatal("disabled API key must not authenticate")
	}

	enabled := true
	if _, err := UpdateAPIKey(created.ID, UpdateAPIKeyInput{Enabled: &enabled}); err != nil {
		t.Fatalf("re-enable API key: %v", err)
	}

	rotated, newSecret, err := RotateAPIKey(created.ID, nil, false)
	if err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	if newSecret == rawSecret || rotated.KeyHash == created.KeyHash {
		t.Fatal("RotateAPIKey did not rotate the secret")
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, "192.0.2.10", false); ok {
		t.Fatal("old secret must fail after rotation")
	}
	if _, ok := AuthenticateAPIKey("Bearer "+newSecret, "192.0.2.10", false); !ok {
		t.Fatal("new secret must authenticate after rotation")
	}

	if err := DeleteAPIKey(created.ID); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	if _, ok := AuthenticateAPIKey("Bearer "+newSecret, "192.0.2.10", false); ok {
		t.Fatal("deleted API key must not authenticate")
	}
}

func TestAPIKeyExpirationAndIPAllowlist(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("apikey-ip", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	if _, err := ValidateAllowedIPs([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected invalid IP error")
	}

	created, rawSecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID:   user.UUID,
		Name:       "IP Restricted",
		Scopes:     []string{rpc.ScopeNodesRead},
		AllowedIPs: []string{"192.0.2.5/24", "2001:db8::1"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if len(created.AllowedIPs) != 2 || created.AllowedIPs[0] != "192.0.2.0/24" {
		t.Fatalf("normalized AllowedIPs = %v", created.AllowedIPs)
	}

	for _, allowed := range []string{"192.0.2.42", "::ffff:192.0.2.42", "192.0.2.42:12345", "2001:db8::1"} {
		if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, allowed, false); !ok {
			t.Fatalf("expected IP %q to be allowed", allowed)
		}
	}
	for _, denied := range []string{"198.51.100.1", "2001:db8::2", ""} {
		if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, denied, false); ok {
			t.Fatalf("expected IP %q to be denied", denied)
		}
	}

	past := time.Now().UTC().Add(-time.Minute)
	if err := dbcore.GetDBInstance().Model(&models.APIKey{}).Where("id = ?", created.ID).Update("expires_at", &past).Error; err != nil {
		t.Fatalf("backdate expiration: %v", err)
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, "192.0.2.42", false); ok {
		t.Fatal("expired API key must not authenticate")
	}
}

func TestAPIKeyUsageTrackingAndLegacyFallback(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("apikey-usage", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	created, rawSecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "Metrics Scraper",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, "203.0.113.8", true); !ok {
		t.Fatal("expected first auth to succeed")
	}
	if _, ok := AuthenticateAPIKey("Bearer "+rawSecret, "203.0.113.9", true); !ok {
		t.Fatal("expected second auth to succeed")
	}

	listed, err := ListAPIKeys()
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListAPIKeys = %d, %v", len(listed), err)
	}
	if listed[0].UsageCount != 2 || listed[0].LastUsedIP != "203.0.113.9" || listed[0].LastUsedAt == nil {
		t.Fatalf("merged usage unexpected: %+v", listed[0])
	}

	if err := FlushAPIKeyUsage(context.Background()); err != nil {
		t.Fatalf("FlushAPIKeyUsage: %v", err)
	}
	var dbRow models.APIKey
	if err := dbcore.GetDBInstance().Where("id = ?", created.ID).First(&dbRow).Error; err != nil {
		t.Fatalf("reload DB row: %v", err)
	}
	if dbRow.UsageCount != 2 || dbRow.LastUsedIP != "203.0.113.9" || dbRow.LastUsedAt == nil {
		t.Fatalf("flushed DB usage unexpected: %+v", dbRow)
	}

	// Legacy config fallback works when no DB key exists, and DB key disable overrides it.
	const legacySecret = "legacy-secret-token-1234"
	if err := config.Set(config.ApiKeyKey, legacySecret); err != nil {
		t.Fatalf("set legacy config api_key: %v", err)
	}
	t.Cleanup(func() {
		_ = config.Set(config.ApiKeyKey, "")
	})
	legacyRes, ok := AuthenticateAPIKey("Bearer "+legacySecret, "127.0.0.1", false)
	if !ok || !legacyRes.IsLegacy || len(legacyRes.Scopes) != 1 || legacyRes.Scopes[0] != rpc.ScopeFullAdmin {
		t.Fatalf("legacy auth = %+v, %v", legacyRes, ok)
	}
}

func TestAPIKeyDataMaskingOption(t *testing.T) {
	resetAccountsState(t)
	user, err := CreateAccount("apikey-mask", "Strong-password1")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	// Default (omitted DataMasking) must be enabled (true).
	created, rawSecret, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID: user.UUID,
		Name:     "AI ReadOnly",
		Scopes:   []string{rpc.ScopeNodesRead},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if !created.DataMasking {
		t.Fatal("expected default DataMasking = true")
	}
	authRes, ok := AuthenticateAPIKey("Bearer "+rawSecret, "127.0.0.1", false)
	if !ok || !authRes.DataMasking {
		t.Fatalf("AuthenticateAPIKey DataMasking = %v, ok=%v", authRes.DataMasking, ok)
	}

	// Explicit false must be preserved on creation.
	explicitFalse := false
	unmasked, rawUnmasked, err := CreateAPIKey(CreateAPIKeyInput{
		UserUUID:    user.UUID,
		Name:        "Unmasked Explicit",
		Scopes:      []string{rpc.ScopeNodesRead},
		DataMasking: &explicitFalse,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey explicit false: %v", err)
	}
	if unmasked.DataMasking {
		t.Fatal("expected explicit DataMasking = false")
	}
	authUnmasked, ok := AuthenticateAPIKey("Bearer "+rawUnmasked, "127.0.0.1", false)
	if !ok || authUnmasked.DataMasking {
		t.Fatalf("AuthenticateAPIKey explicit false = %v, ok=%v", authUnmasked.DataMasking, ok)
	}

	disabled := false
	updated, err := UpdateAPIKey(created.ID, UpdateAPIKeyInput{DataMasking: &disabled})
	if err != nil {
		t.Fatalf("UpdateAPIKey: %v", err)
	}
	if updated.DataMasking {
		t.Fatal("expected DataMasking = false after update")
	}
	authRes2, ok := AuthenticateAPIKey("Bearer "+rawSecret, "127.0.0.1", false)
	if !ok || authRes2.DataMasking {
		t.Fatalf("AuthenticateAPIKey after disable DataMasking = %v, ok=%v", authRes2.DataMasking, ok)
	}
}
