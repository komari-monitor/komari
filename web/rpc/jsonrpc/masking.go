package jsonrpc

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"regexp"
	"strings"

	"github.com/komari-monitor/komari/database/auditlog"
)

const maskedRedacted = "[REDACTED]"

var (
	pemPrivateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerSecretPattern  = regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._\-~+/=]{8,}`)
	komariKeyPattern     = regexp.MustCompile(`\bkmk_[A-Za-z0-9]{8,}\b`)
	kvSecretPattern      = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])([A-Za-z0-9_-]*(?:password|passwd|pwd|secret|api_key|api-key|apikey|access_key|access-key|private_key|private-key|auth_key|auth-key|signing_key|signing-key|session_id|session-id|terminal_id|terminal-id|token|authorization|cookie|passphrase)(?:[_-](?:key|value|hash|secret|token|id))?)(["']?\s*[:=]\s*)('[^']*'|"[^"]*"|[^\s,;)"'}\]&]+)`)
	ipv4LiteralPattern   = regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}\b`)
	ipv6CandidatePattern = regexp.MustCompile(`(?i)(?:[0-9a-f]{0,4}:){2,7}[0-9a-f]{0,4}(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){0,3}(?:%[A-Za-z0-9_.-]+)?`)
)

// redactMaskedResult applies recursive data masking to an RPC result when the
// calling API key has DataMasking enabled.
func redactMaskedResult(method string, result any) any {
	if result == nil {
		return nil
	}
	// admin:fileCreateTransferToken explicitly issues a short-lived transfer token
	// and ready-to-use upload/download URLs for the caller.
	if method == "admin:fileCreateTransferToken" {
		return result
	}

	raw, err := json.Marshal(result)
	if err != nil {
		return result
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return result
	}
	return maskJSONValue("", decoded)
}

func maskJSONValue(key string, value any) any {
	if value == nil {
		return nil
	}
	lowerKey := strings.ToLower(strings.TrimSpace(key))

	if isMaskedSecretKey(lowerKey) {
		if s, ok := value.(string); ok {
			if strings.TrimSpace(s) == "" {
				return ""
			}
			return maskedRedacted
		}
		if b, ok := value.(bool); ok {
			return b
		}
		return maskedRedacted
	}

	if lowerKey == "remark" || lowerKey == "script" || lowerKey == "body" || lowerKey == "headers" {
		if s, ok := value.(string); ok {
			if strings.TrimSpace(s) == "" {
				return ""
			}
			return maskedRedacted
		}
		return maskedRedacted
	}
	if lowerKey == "addition" {
		if s, ok := value.(string); ok {
			return maskJSONStringField(s)
		}
	}

	switch v := value.(type) {
	case map[string]any:
		return maskJSONObject(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = maskJSONValue(key, item)
		}
		return out
	case string:
		return maskStringByKey(lowerKey, v)
	default:
		return value
	}
}

func maskJSONObject(obj map[string]any) map[string]any {
	out := make(map[string]any, len(obj))
	isBase64Content := strings.EqualFold(stringValue(obj["encoding"]), "base64")
	for k, v := range obj {
		if k == "rows" {
			if _, hasCols := obj["columns"].([]any); hasCols {
				continue
			}
		}
		if k == "content" && isBase64Content {
			out[k] = v
			continue
		}
		out[k] = maskJSONValue(k, v)
	}
	// Tabular database query responses put column names in "columns" and values
	// in "rows"; propagate column names so sensitive DB columns are masked too.
	if colsRaw, hasCols := obj["columns"].([]any); hasCols {
		if rowsRaw, hasRows := obj["rows"].([]any); hasRows {
			colNames := make([]string, len(colsRaw))
			keyColIdx := -1
			valueColIdx := -1
			for i, col := range colsRaw {
				if s, ok := col.(string); ok {
					colNames[i] = s
					switch strings.ToLower(strings.TrimSpace(s)) {
					case "key", "name", "config_key":
						if keyColIdx == -1 {
							keyColIdx = i
						}
					case "value", "val", "config_value":
						if valueColIdx == -1 {
							valueColIdx = i
						}
					}
				}
			}
			maskedRows := make([]any, len(rowsRaw))
			for rIdx, rowAny := range rowsRaw {
				rowSlice, ok := rowAny.([]any)
				if !ok {
					maskedRows[rIdx] = rowAny
					continue
				}
				rowDynamicKey := ""
				if keyColIdx >= 0 && keyColIdx < len(rowSlice) {
					if s, ok := rowSlice[keyColIdx].(string); ok {
						rowDynamicKey = strings.TrimSpace(s)
					}
				}
				maskedRow := make([]any, len(rowSlice))
				for cIdx, cell := range rowSlice {
					colKey := ""
					if cIdx < len(colNames) {
						colKey = colNames[cIdx]
					}
					if cIdx == valueColIdx && rowDynamicKey != "" {
						maskedCell := maskJSONValue(rowDynamicKey, cell)
						if s, ok := maskedCell.(string); ok && maskedCell == cell {
							maskedCell = redactFreeformText(s)
						}
						maskedRow[cIdx] = maskedCell
						continue
					}
					maskedCell := maskJSONValue(colKey, cell)
					if s, ok := maskedCell.(string); ok && maskedCell == cell {
						maskedCell = redactFreeformText(s)
					}
					maskedRow[cIdx] = maskedCell
				}
				maskedRows[rIdx] = maskedRow
			}
			out["rows"] = maskedRows
		}
	}
	return out
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func maskJSONStringField(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return redactFreeformText(raw)
	}
	masked := maskJSONValue("", parsed)
	encoded, err := json.Marshal(masked)
	if err != nil {
		return maskedRedacted
	}
	return string(encoded)
}

func isMaskedSecretKey(lowerKey string) bool {
	if lowerKey == "" {
		return false
	}
	if auditlog.IsSensitiveKey(lowerKey) {
		return true
	}
	switch lowerKey {
	case "session", "session_id", "terminal_id", "key_prefix", "key_last4", "masked_key":
		return true
	default:
		return false
	}
}

func isIPFieldKey(lowerKey string) bool {
	if strings.HasSuffix(lowerKey, "_ip") || strings.HasSuffix(lowerKey, "_ips") || strings.HasSuffix(lowerKey, "_cidr") || strings.Contains(lowerKey, "cidr") {
		return true
	}
	switch lowerKey {
	case "ipv4", "ipv6", "ip", "ips", "latest_ip", "last_used_ip", "client_ip", "remote_ip", "allowed_ips", "cidr":
		return true
	default:
		return false
	}
}

func isFreeformTextKey(lowerKey string) bool {
	switch lowerKey {
	case "command", "result", "output", "content", "text", "message", "logs", "preview", "cmdline",
		"note", "notes", "description", "detail", "details", "stderr", "stdout", "error":
		return true
	default:
		return false
	}
}

func maskStringByKey(lowerKey, value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	switch {
	case isIPFieldKey(lowerKey):
		return maskIPListString(value)
	case strings.Contains(lowerKey, "dsn"):
		return maskIPLiterals(auditlog.RedactDSN(value))
	case lowerKey == "url" || lowerKey == "endpoint" || strings.HasSuffix(lowerKey, "_url") || strings.HasSuffix(lowerKey, "url"):
		return maskIPLiterals(auditlog.RedactURL(value))
	case lowerKey == "target":
		return maskIPLiterals(auditlog.RedactURL(maskIPListStringIfValid(value)))
	case isFreeformTextKey(lowerKey):
		return redactFreeformText(value)
	default:
		return value
	}
}

func maskIPListStringIfValid(value string) string {
	if _, err := netip.ParseAddr(strings.TrimSpace(value)); err == nil {
		return maskSingleIPOrCIDR(value)
	}
	if _, err := netip.ParsePrefix(strings.TrimSpace(value)); err == nil {
		return maskSingleIPOrCIDR(value)
	}
	return value
}

func maskIPListString(value string) string {
	if strings.ContainsAny(value, ",\n\r") {
		parts := strings.FieldsFunc(value, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r'
		})
		masked := make([]string, 0, len(parts))
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			masked = append(masked, maskSingleIPOrCIDR(trimmed))
		}
		return strings.Join(masked, ", ")
	}
	return maskSingleIPOrCIDR(value)
}

func maskSingleIPOrCIDR(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	if strings.Contains(trimmed, "/") {
		if prefix, err := netip.ParsePrefix(trimmed); err == nil {
			maskedAddr := maskAddr(prefix.Addr())
			return maskedAddr + "/" + strings.SplitN(trimmed, "/", 2)[1]
		}
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return maskAddr(addr)
	}
	return maskIPLiterals(trimmed)
}

func maskAddr(addr netip.Addr) string {
	addr = addr.Unmap()
	if addr.Is4() {
		return strings.SplitN(addr.String(), ".", 2)[0] + ".*.*.*"
	}
	parts := strings.Split(addr.StringExpanded(), ":")
	if len(parts) > 0 {
		prefix := strings.TrimLeft(parts[0], "0")
		if prefix == "" {
			prefix = "0"
		}
		return prefix + ":*:*:*:*:*:*:*"
	}
	return "*:*:*:*:*:*:*"
}

func redactFreeformText(text string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	out := pemPrivateKeyPattern.ReplaceAllString(text, "[REDACTED PRIVATE KEY]")
	out = bearerSecretPattern.ReplaceAllString(out, "$1 "+maskedRedacted)
	out = komariKeyPattern.ReplaceAllString(out, "kmk_"+maskedRedacted)
	out = auditlog.RedactDSN(out)
	out = kvSecretPattern.ReplaceAllString(out, "${1}${2}${3}"+maskedRedacted)
	out = maskIPLiterals(out)
	return out
}

func maskIPLiterals(text string) string {
	return maskIPv4Literals(maskIPv6Literals(text))
}

func maskIPv6Literals(text string) string {
	if text == "" || !strings.Contains(text, ":") {
		return text
	}
	indices := ipv6CandidatePattern.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, loc := range indices {
		start, end := loc[0], loc[1]
		b.WriteString(text[last:start])
		candidate := text[start:end]
		if (start > 0 && isIdentChar(text[start-1])) || (end < len(text) && isIdentChar(text[end])) {
			b.WriteString(candidate)
			last = end
			continue
		}
		addrPart := candidate
		if zoneIdx := strings.IndexByte(addrPart, '%'); zoneIdx >= 0 {
			addrPart = addrPart[:zoneIdx]
		}
		addr, err := netip.ParseAddr(addrPart)
		if err != nil || !addr.Is6() || addr.IsLoopback() || addr.IsUnspecified() {
			b.WriteString(candidate)
		} else {
			b.WriteString(maskAddr(addr))
		}
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}

func isIdentChar(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func maskIPv4Literals(text string) string {
	if text == "" {
		return text
	}
	indices := ipv4LiteralPattern.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, loc := range indices {
		start, end := loc[0], loc[1]
		b.WriteString(text[last:start])
		ipStr := text[start:end]
		if shouldKeepLiteralIP(text, start, end, ipStr) {
			b.WriteString(ipStr)
		} else {
			firstOctet := strings.SplitN(ipStr, ".", 2)[0]
			b.WriteString(firstOctet)
			b.WriteString(".*.*.*")
		}
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}

func shouldKeepLiteralIP(full string, start, end int, ipStr string) bool {
	if ipStr == "127.0.0.1" || ipStr == "0.0.0.0" || ipStr == "255.255.255.255" {
		return true
	}
	if start > 0 && full[start-1] == '.' {
		return true
	}
	if end < len(full) && full[end] == '.' {
		return true
	}
	return false
}
