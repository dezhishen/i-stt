package asr

import (
	"strings"
	"unicode/utf8"
)

// SanitizeUTF8 去掉尾部被截断的"半个" UTF-8 字符。
//
// whisper 的 token 是字节级 BPE：max_tokens 截断时可能正好停在多字节字符中间，
// 于是段落文本末尾留着半个汉字。这串字节本身不是合法 UTF-8，JSON 编码时会被
// 替换成 U+FFFD（�），调用方看到的就是"结尾一个乱码"。
//
// 处理方式：回退到最近的合法字符边界（只削尾部，不动中间内容）。
func SanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	for i := len(s) - 1; i > 0; i-- {
		if !utf8.RuneStart(s[i]) {
			continue
		}
		if utf8.ValidString(s[:i]) {
			return s[:i]
		}
	}
	// 中间也混了非法字节（理论上不会出现）：整体过滤掉非法部分
	return strings.ToValidUTF8(s, "")
}
