package whispercpp

import (
	"strings"
	"unicode"
)

// 重复循环（repetition loop）检测与折叠。
//
// whisper 在低信噪比的短音频上会陷入"A A A A …"：同一句话反复生成到段落上限。
// 此时 encoder 早已算完，耗时全花在解码上（实测 1.7s 语音生成 140+ 字，耗时 6.6s，
// 正常应为 1.3-1.6s）。
//
// 检测到之后用一次更高的 temperature 重解即可跳出循环——这正是 whisper 自带温度
// 回退机制的作用，但那个机制代价不受控（默认 5 候选 × 最多 6 次），所以这里自己做
// "只在必要时重解一次"。

// MaxCharsPerSecond 是语速上限。中文正常说话 4–7 字/秒，
// 超过 12 基本只可能是重复循环或幻觉。
const MaxCharsPerSecond = 12.0

// minRepeats 是判定"循环"所需的最少重复次数：2 次可能是正常强调（"好的好的"）。
const minRepeats = 3

// minSpeechRatio 是"这段音频里确实有语音"的门限：高于它却拿到空结果，
// 说明是模型判了 no_speech（短语音常见），而不是音频里没人说话。
const minSpeechRatio = 0.2

// LooksLooped 判断转写结果是否明显陷入重复循环。
func LooksLooped(text string, durSec float64) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	runes := []rune(text)
	// 语速异常：短音频吐出超量文本
	if durSec > 0 && float64(len(runes))/durSec > MaxCharsPerSecond {
		return true
	}
	_, reps := repeatedBlock(runes)
	return reps >= minRepeats
}

// CollapseRepeats 把「A A A …」压成一次 A；没折叠时返回原文本。
//
// 这是兜底：重解也跳不出循环时，至少别把 20 遍原样吐给调用方。
// 只在"整段基本由一个小块平铺而成"时动手，正常文本不会被误压。
func CollapseRepeats(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) < 6 {
		return text, false
	}
	blk, reps := repeatedBlock(runes)
	if reps < minRepeats || blk <= 0 {
		return text, false
	}
	return string(runes[:blk]), true
}

// repeatedBlock 找出从开头起、重复次数达标且占多数的最短块。
// 返回块长度与重复次数；没有则返回 (0, 0)。
//
// 允许最后一段是"被截断的半块"或纯标点——whisper 的循环常常停在 18.5 遍。
func repeatedBlock(runes []rune) (blk int, reps int) {
	for b := 2; b*minRepeats <= len(runes); b++ {
		n := 1
		for (n+1)*b <= len(runes) && runesEqual(runes[(n-1)*b:n*b], runes[n*b:(n+1)*b]) {
			n++
		}
		if n < minRepeats {
			continue
		}
		consumed := n * b
		// 重复部分要占多数（至少一半），否则可能只是开头恰好重复
		if consumed*2 < len(runes) {
			continue
		}
		if tail := runes[consumed:]; len(tail) > 0 &&
			!isPrefixOf(tail, runes[:b]) && !isPunctOnly(string(tail)) {
			continue
		}
		return b, n
	}
	return 0, 0
}

func runesEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isPrefixOf(x, block []rune) bool {
	if len(x) > len(block) {
		return false
	}
	for i := range x {
		if x[i] != block[i] {
			return false
		}
	}
	return true
}

func isPunctOnly(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("。，、！？；：,.!?;: ", r) {
			return false
		}
	}
	return true
}

// maxRepeatCopies 是短音频重复拼接的份数上限。
// 优先"重复内容"而不是"补静音"：0.15s 的语音重复 8 份也能拉到 1.2s，
// 而补静音只会让 no_speech_prob 更高。上限只是防止 50ms 的碎片被放大几十份。
const maxRepeatCopies = 8

// whisperMinInputSec 是 whisper.cpp 的硬性下限：mel 少于 100 帧时 whisper_full
// 直接 return 0，一个字都不会出（upstream issue #39）。
//
// 注意帧数换算：16000 采样的 1.00s 只有 99 帧（末帧被丢掉），实测日志就是
// "input is too short - 990 ms"。所以补静音的目标要留 100ms 余量。
const (
	whisperMinInputSec = 1.0
	whisperPadTarget   = 1.1
)

// ---------------------------------------------------------------- 近似重复

// SplitUnits 把文本切成"内容块 + 尾随标点"的序列。
// 例如 "你好啊!你好!你好!你好" → ["你好啊!", "你好!", "你好!", "你好"]。
func SplitUnits(text string) []string {
	var units []string
	var cur []rune
	for _, r := range []rune(strings.TrimSpace(text)) {
		cur = append(cur, r)
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			units = append(units, string(cur))
			cur = cur[:0]
		}
	}
	if len(cur) > 0 {
		units = append(units, string(cur))
	}
	return units
}

// coreOf 去掉标点/空白，只留字母与数字（标点种类繁多：! ！ 。 ，﹑ 都出现过）。
func coreOf(s string) []rune {
	var out []rune
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			out = append(out, r)
		}
	}
	return out
}

// similarUnit 判断两块是否"同一个内容"：核心相同，或者一方是另一方的前缀
// （whisper 对同一段音频的不同副本可能吐出"你好啊" / "你好"）。
func similarUnit(a, b string) bool {
	ca, cb := coreOf(a), coreOf(b)
	if len(ca) == 0 || len(cb) == 0 {
		return false
	}
	if runesEqual(ca, cb) {
		return true
	}
	short, long := ca, cb
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) < 2 || len(short)*2 < len(long) {
		return false
	}
	return isPrefixOf(short, long)
}

// CollapseNearRepeats 折叠"块长度不一致 / 标点不同"的重复序列：
//
//	"你好啊!你好!你好!你好" → "你好啊!"
//
// 只在连续 3 块以上近似时动手；保留第一块的原文与标点。
func CollapseNearRepeats(text string) (string, bool) {
	units := SplitUnits(text)
	if len(units) < 3 {
		return text, false
	}
	var out []string
	changed := false
	for i := 0; i < len(units); {
		j := i + 1
		for j < len(units) && similarUnit(units[i], units[j]) {
			j++
		}
		if j-i >= minRepeats {
			out = append(out, units[i])
			changed = true
		} else {
			out = append(out, units[i:j]...)
		}
		i = j
	}
	if !changed {
		return text, false
	}
	return strings.Join(out, ""), true
}
