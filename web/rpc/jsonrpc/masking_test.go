package jsonrpc

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestRedactMaskedResult(t *testing.T) {
	raw := map[string]any{
		"name":      "edge-tokyo-1",
		"ipv4":      "203.0.113.42",
		"ipv6":      "2001:db8:85a3::8a2e:370:7334",
		"token":     "client-secret-token",
		"remark":    "root pass: Hunter2! host 10.20.30.40",
		"addition":  `{"webhook":"https://hooks.example.com","secret":"top-secret","allow_cidr":"198.51.100.0/24"}`,
		"dsn":       "postgres://admin:supersecret@db.internal:5432/komari",
		"nested":    map[string]any{"api_key": "kmk_secret123456", "note": "curl -H 'Authorization: Bearer mysecrettoken123' http://192.0.2.55:8080"},
		"columns":   []any{"id", "username", "password", "ip", "note"},
		"rows":      []any{[]any{1, "alice", "hash123", "192.0.2.88", "ip=198.51.100.7 secret=xyz"}},
		"encoding":  "utf8",
		"content":   "Bearer super_secret_token_999 from 203.0.113.99",
	}

	maskedAny := redactMaskedResult("admin:getClient", raw)
	masked, ok := maskedAny.(map[string]any)
	if !ok {
		t.Fatalf("unexpected redacted type %T", maskedAny)
	}
	if masked["name"] != "edge-tokyo-1" {
		t.Fatalf("name changed unexpectedly: %v", masked["name"])
	}
	if masked["ipv4"] != "203.*.*.*" {
		t.Fatalf("ipv4 = %v, want 203.*.*.*", masked["ipv4"])
	}
	if masked["ipv6"] != "2001:*:*:*:*:*:*:*" {
		t.Fatalf("ipv6 = %v", masked["ipv6"])
	}
	if masked["token"] != maskedRedacted {
		t.Fatalf("token = %v, want %s", masked["token"], maskedRedacted)
	}
	if masked["remark"] != maskedRedacted {
		t.Fatalf("remark = %v, want %s", masked["remark"], maskedRedacted)
	}
	additionStr, _ := masked["addition"].(string)
	if additionStr == "" || containsAny(additionStr, "top-secret", "198.51.100.0/24") {
		t.Fatalf("addition leaked secret/CIDR: %s", additionStr)
	}
	if dsnStr, _ := masked["dsn"].(string); containsAny(dsnStr, "supersecret") {
		t.Fatalf("dsn leaked password: %s", dsnStr)
	}
	nested := masked["nested"].(map[string]any)
	if nested["api_key"] != maskedRedacted {
		t.Fatalf("nested api_key = %v", nested["api_key"])
	}
	if noteStr, _ := nested["note"].(string); containsAny(noteStr, "mysecrettoken123", "192.0.2.55") {
		t.Fatalf("nested freeform text leaked secret/IP: %s", noteStr)
	}
	rows := masked["rows"].([]any)
	row := rows[0].([]any)
	if row[2] != maskedRedacted {
		t.Fatalf("dbQuery password column = %v, want %s", row[2], maskedRedacted)
	}
	if row[3] != "192.*.*.*" {
		t.Fatalf("dbQuery ip column = %v, want 192.*.*.*", row[3])
	}
	if s, _ := row[4].(string); containsAny(s, "198.51.100.7", "xyz") {
		t.Fatalf("dbQuery note leaked: %s", s)
	}
	if contentStr, _ := masked["content"].(string); containsAny(contentStr, "super_secret_token_999", "203.0.113.99") {
		t.Fatalf("utf8 content leaked: %s", contentStr)
	}

	// Base64 binary fileRead content must remain untouched so decoding stays lossless.
	b64Payload := base64.StdEncoding.EncodeToString([]byte("192.0.2.1"))
	fileRes := redactMaskedResult("admin:fileRead", map[string]any{
		"encoding": "base64",
		"content":  b64Payload,
	}).(map[string]any)
	if fileRes["content"] != b64Payload {
		t.Fatalf("base64 content modified: %v != %v", fileRes["content"], b64Payload)
	}

	// Transfer tokens stay usable under data masking.
	tokRes := map[string]any{"token": "raw-preview-tok", "url": "https://panel.test/api/preview/..."}
	if redactMaskedResult("admin:fileCreateTransferToken", tokRes).(map[string]any)["token"] != "raw-preview-tok" {
		t.Fatal("transfer token was unexpectedly redacted")
	}
}

func TestRedactSessionsEnvSecretsIPv6AndDBKV(t *testing.T) {
	// 1. admin:getSessions must redact live session cookies while admin:terminalList keeps "sessions" array.
	sessResp := redactMaskedResult("admin:getSessions", map[string]any{
		"current": "",
		"data": []any{
			map[string]any{
				"uuid":      "user-1",
				"session":   "live-session-cookie-secret",
				"ip":        "198.51.100.12",
				"latest_ip": "2001:db8::99",
			},
		},
	}).(map[string]any)
	sessItem := sessResp["data"].([]any)[0].(map[string]any)
	if sessItem["session"] != maskedRedacted {
		t.Fatalf("session cookie leaked: %v", sessItem["session"])
	}
	if sessItem["ip"] != "198.*.*.*" || sessItem["latest_ip"] != "2001:*:*:*:*:*:*:*" {
		t.Fatalf("session IPs not masked: %+v", sessItem)
	}

	termResp := redactMaskedResult("admin:terminalList", map[string]any{
		"sessions": []any{
			map[string]any{"request_id": "req-1", "uuid": "node-1"},
		},
	}).(map[string]any)
	if _, ok := termResp["sessions"].([]any); !ok {
		t.Fatalf("terminalList sessions array was unexpectedly redacted: %+v", termResp)
	}

	// 2. Underscore-prefixed env secrets & headers & query params & IPv6 literals in freeform text.
	envText := "DB_PASSWORD=hunter2\nexport GITHUB_TOKEN=\"ghp_secret999\"\nOPENAI_API_KEY=sk-proj-abc\nCLIENT_SECRET_KEY=topsec\nAWS_ACCESS_KEY_ID=AKIA123456\nX-API-Key: hdrsecret\nurl=https://a.test/cb?access_token=qtok123&ok=1\nTerminal session: client=n1, terminal_id=liveTermSecret987, status=active\nmax_tokens=4096 password_enabled=true\npeer=http://[2001:db8:85a3::1]:8080 local=::1 time=12:34:56 ns=std::bad mapped=::ffff:203.0.113.9"
	redactedEnv := redactFreeformText(envText)
	if containsAny(redactedEnv, "hunter2", "ghp_secret999", "sk-proj-abc", "topsec", "AKIA123456", "hdrsecret", "qtok123", "liveTermSecret987", "2001:db8:85a3::1", "203.0.113.9") {
		t.Fatalf("freeform redaction leaked sensitive material: %s", redactedEnv)
	}
	for _, want := range []string{"&ok=1", "max_tokens=4096", "password_enabled=true", "local=::1", "time=12:34:56", "ns=std::bad", "2001:*:*:*:*:*:*:*", "203.*.*.*"} {
		if !contains(redactedEnv, want) {
			t.Fatalf("freeform redaction unexpectedly altered %q in: %s", want, redactedEnv)
		}
	}

	// 3. dbQuery KV tables (configs) and aliased columns.
	dbResp := redactMaskedResult("admin:dbQuery", map[string]any{
		"columns": []any{"key", "value", "aliased_col"},
		"rows": []any{
			[]any{"auto_discovery_key", "raw-discovery-secret", "http://[2001:db8::5]:8080"},
			[]any{"sitename", "Komari", "DB_PASSWORD=xyz 192.0.2.44"},
		},
	}).(map[string]any)
	rows := dbResp["rows"].([]any)
	row0 := rows[0].([]any)
	if row0[1] != maskedRedacted {
		t.Fatalf("configs auto_discovery_key leaked: %v", row0[1])
	}
	if s, _ := row0[2].(string); contains(s, "2001:db8::5") || !contains(s, "2001:*:*:*:*:*:*:*") {
		t.Fatalf("aliased IPv6 column not masked: %v", row0[2])
	}
	row1 := rows[1].([]any)
	if row1[1] != "Komari" {
		t.Fatalf("non-sensitive sitename altered: %v", row1[1])
	}
	if s, _ := row1[2].(string); containsAny(s, "xyz", "192.0.2.44") {
		t.Fatalf("aliased freeform column leaked: %v", row1[2])
	}
}

func TestDispatchAppliesPrincipalDataMasking(t *testing.T) {
	const testMethod = "common:_maskingTestEcho"
	_ = rpc.Register(testMethod, func(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
		return map[string]any{
			"ipv4":  "198.51.100.25",
			"token": "secret-tok-123",
		}, nil
	})

	maskedMeta := &rpc.ContextMeta{
		Principal: rpc.NewScopedAPIKeyPrincipalWithMasking("k-mask", "Masked", []string{rpc.ScopeFullAdmin}, true),
	}
	respMasked := Dispatch(context.Background(), maskedMeta, rpc.NewRequest(1, testMethod, nil))
	if respMasked.Error != nil {
		t.Fatalf("unexpected error: %+v", respMasked.Error)
	}
	m := respMasked.Result.(map[string]any)
	if m["ipv4"] != "198.*.*.*" || m["token"] != maskedRedacted {
		t.Fatalf("masked Dispatch result = %+v", m)
	}

	plainMeta := &rpc.ContextMeta{
		Principal: rpc.NewScopedAPIKeyPrincipalWithMasking("k-plain", "Plain", []string{rpc.ScopeFullAdmin}, false),
	}
	respPlain := Dispatch(context.Background(), plainMeta, rpc.NewRequest(2, testMethod, nil))
	p := respPlain.Result.(map[string]any)
	if p["ipv4"] != "198.51.100.25" || p["token"] != "secret-tok-123" {
		t.Fatalf("unmasked Dispatch result mutated: %+v", p)
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if n != "" && len(s) > 0 && contains(s, n) {
			return true
		}
	}
	return false
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
