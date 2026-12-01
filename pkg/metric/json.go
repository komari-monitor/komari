package metric

// Function index: L15 encodeMap L29 decodeMap L45 decodeMapString L52 decodeMapBytes L80 tagsFingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// encodeMap encodes a string map as JSON.
//
// encodeMap 将字符串 map 编码为 JSON 字符串，nil 会按空对象处理。
func encodeMap(m map[string]string) (string, error) {
	if len(m) == 0 {
		return emptyTagsJSON, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodeMap decodes a scanned JSON value into a string map.
//
// decodeMap 将数据库扫描出的 JSON 值还原为字符串 map。
func decodeMap(v any) (map[string]string, error) {
	switch x := v.(type) {
	case nil:
		return map[string]string{}, nil
	case string:
		return decodeMapString(x)
	case []byte:
		return decodeMapBytes(x)
	default:
		return nil, fmt.Errorf("unsupported json value type %T", v)
	}
}

// decodeMapString decodes a JSON object string into a string map.
//
// decodeMapString 将 JSON 字符串解码为字符串 map。
func decodeMapString(s string) (map[string]string, error) {
	if s == "" || s == emptyTagsJSON || s == "null" {
		return map[string]string{}, nil
	}
	return decodeMapBytes([]byte(s))
}

func decodeMapBytes(data []byte) (map[string]string, error) {
	if len(data) == 0 || string(data) == emptyTagsJSON || string(data) == "null" {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}

// tagsFingerprint returns a stable hex fingerprint of a tag set, used as the
// rollups table's tags_hash key column. Equal tag maps (regardless of Go map
// iteration order) hash identically, so each distinct tag combination becomes
// its own rollup series; an empty/nil tag map hashes to the fingerprint of "{}".
//
// tagsFingerprint 为标签集合生成稳定的十六进制指纹，用作 rollups 表的
// tags_hash key 列。相同标签 map（无论 Go map 迭代顺序如何）都会得到相同 hash，
// 因此每种不同标签组合都会成为自己的 rollup 序列；空或 nil 标签 map 会得到 "{}"
// 的指纹。
const (
	emptyTagsHash = "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	emptyTagsJSON = "{}"
)

func tagsFingerprint(m map[string]string) (hash string, canonical string, err error) {
	if len(m) == 0 {
		return emptyTagsHash, emptyTagsJSON, nil
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), string(encoded), nil
}
