package utils

// Function index: L11 DataMasking L112 allMasked L121 normalizedMaskInput L129 maskDistance

import (
	"slices"
	"strings"
	"unicode/utf8"
)

func DataMasking(str string, private []string) string {
	if str == "" || len(private) == 0 {
		return str
	}
	mask := "********"

	// 相似度阈值，可根据需要调节（0~1，越大越严格）
	const threshold = 0.8

	// 预处理 private 中的词，去掉空、重复
	uniq := make(map[string]struct{})
	var words []string
	for _, w := range private {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if _, ok := uniq[w]; ok {
			continue
		}
		uniq[w] = struct{}{}
		words = append(words, w)
	}
	if len(words) == 0 {
		return normalizedMaskInput(str)
	}
	runes := []rune(str)
	n := len(runes)
	var toMask []bool
	var row []int
	// 逐词进行滑动窗口匹配 + 模糊匹配（Levenshtein 相似度）
	for _, w := range words {
		wRunes := []rune(w)
		wl := len(wRunes)
		if wl > n {
			continue
		}
		if wl >= 5 && len(row) < wl+1 {
			row = make([]int, wl+1)
		}

		// 滑动窗口大小采用敏感词长度
		for i := 0; i <= n-wl; i++ {
			if toMask != nil && allMasked(toMask[i:i+wl]) { // 已全被标记则跳过
				continue
			}
			window := runes[i : i+wl]
			match := slices.Equal(window, wRunes)
			// For lengths below five, one edit already puts similarity below 0.8.
			if !match && wl >= 5 {
				match = 1-float64(maskDistance(window, wRunes, row))/float64(wl) >= threshold
			}
			if match {
				if toMask == nil {
					toMask = make([]bool, n)
				}
				for k := 0; k < wl; k++ {
					toMask[i+k] = true
				}
			}
		}
	}

	// 构造输出：连续的掩码段只输出一次；如果原始被遮蔽长度>5，展示首尾字符
	if toMask == nil {
		return normalizedMaskInput(str)
	}
	var b strings.Builder
	plainBytes := 0
	for i, masked := range toMask {
		if !masked {
			plainBytes += utf8.RuneLen(runes[i])
		}
	}
	// Size from visible text so a fully masked message does not retain its original length.
	b.Grow(plainBytes + len(mask) + 2*utf8.UTFMax)
	i := 0
	for i < n {
		if toMask[i] {
			start := i
			for i < n && toMask[i] {
				i++
			}
			end := i // 不包含
			segLen := end - start
			if segLen > 5 {
				b.WriteRune(runes[start])
				b.WriteString(mask)
				b.WriteRune(runes[end-1])
			} else {
				b.WriteString(mask)
			}
		} else {
			b.WriteRune(runes[i])
			i++
		}
	}
	return b.String()
}

// allMasked 判断一个区间是否全部已经被标记
func allMasked(bools []bool) bool {
	for _, v := range bools {
		if !v {
			return false
		}
	}
	return true
}

func normalizedMaskInput(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}

// maskDistance reuses one row across windows of the same length.
func maskDistance(a, b []rune, row []int) int {
	row = row[:len(b)+1]
	for j := range row {
		row[j] = j
	}
	for i, x := range a {
		diagonal := row[0]
		row[0] = i + 1
		for j, y := range b {
			cost := 0
			if x != y {
				cost = 1
			}
			above := row[j+1]
			row[j+1] = min(above+1, row[j]+1, diagonal+cost)
			diagonal = above
		}
	}
	return row[len(b)]
}
