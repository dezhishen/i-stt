package asr

import (
	"fmt"
	"strings"
)

// MaxPromptRunes 是 initial_prompt 的 rune 预算。
//
// whisper 的 initial_prompt 上限约 224 token；中文大致 1 token/字，
// 因此取 200 rune 作为保守预算，超出部分主动截断（DESIGN.md §5.5）。
const MaxPromptRunes = 200

// BuildPrompt 用基础提示词与词典词表合成 initial_prompt。
//
// 返回合成后的提示词与被丢弃的词数；调用方负责在丢弃时记录日志。
func BuildPrompt(base string, vocab []string) (prompt string, dropped int) {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "以下是普通话的句子，请转写为简体中文。"
	}

	// 基础提示词本身超预算时先截断，保证词表仍有空间可用。
	if r := []rune(base); len(r) > MaxPromptRunes {
		base = string(r[:MaxPromptRunes])
	}

	used := len([]rune(base))
	var words []string
	dropped = 0
	for _, w := range vocab {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		// 首个词前需要 "。"，其后每个词需要 "、"
		cost := len([]rune(w)) + 1
		if used+cost+1 > MaxPromptRunes { // +1 留给结尾句号
			dropped++
			continue
		}
		words = append(words, w)
		used += cost
	}
	if len(words) == 0 {
		return base, dropped
	}
	return base + "。" + strings.Join(words, "、") + "。", dropped
}

// PromptRunes 返回提示词的 rune 数（即 /dict 的 prompt_chars 字段）。
func PromptRunes(prompt string) int { return len([]rune(prompt)) }

// Describe 便于排查提示词内容。
func Describe(prompt string) string {
	return fmt.Sprintf("%d chars", PromptRunes(prompt))
}
