package whispercpp

import "strings"

// 重复循环（repetition loop）检测。
//
// whisper 在低信噪比的短音频上会陷入"A A A A …"：同一句话反复生成到
// 段落上限。此时 encoder 早已算完，耗时全花在解码上（实测 1.7s 语音
// 生成 140+ 字，耗时 6.6s，正常应为 1.3-1.6s）。
//
// 检测到之后用一次更高的 temperature 重解即可跳出循环——这正是 whisper
// 自带温度回退机制的作用，但那个机制代价不受控（默认 5 候选 × 最多 6 次），
// 所以这里自己做"只在必要时重解一次"。

// MaxCharsPerSecond 是语速上限。中文正常说话 4–7 字/秒，
// 超过 12 基本只可能是重复循环或幻觉。
const MaxCharsPerSecond = 12.0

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
	return tiledByRepeat(runes)
}

// tiledByRepeat 判断整段文本是不是由一个小块平铺而成
// （例如"关闭主握的空谷"重复 20 次）。
func tiledByRepeat(runes []rune) bool {
	// 至少重复 3 次才有意义；块长从 2 个字开始（"好的"也算块）。
	for blk := 2; blk*3 <= len(runes); blk++ {
		if len(runes)%blk != 0 {
			continue
		}
		tiled := true
		for i := blk; i < len(runes); i++ {
			if runes[i] != runes[i%blk] {
				tiled = false
				break
			}
		}
		if tiled {
			return true
		}
	}
	return false
}

// CollapseRepeats 把「A A A …」压成一次 A；没折叠时返回原文本。
//
// 这是兜底：重解也跳不出循环时，至少别把 20 遍原样吐给调用方。
// 只在整段能被一个小块平铺时动手，正常文本（哪怕有"好的好的"）不会被误压。
func CollapseRepeats(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) < 9 {
		return text, false
	}
	// 允许尾部有少量标点/空白不参与平铺
	for blk := 2; blk*3 <= len(runes); blk++ {
		reps := len(runes) / blk
		if reps < 3 {
			break
		}
		tiled := true
		for i := blk; i < reps*blk; i++ {
			if runes[i] != runes[i%blk] {
				tiled = false
				break
			}
		}
		if tiled {
			// 尾巴（不足一个块的部分）如果是空的或纯标点，一并丢掉
			if rest := string(runes[reps*blk:]); strings.TrimSpace(rest) != "" &&
				!isPunctOnly(rest) {
				continue
			}
			return string(runes[:blk]), true
		}
	}
	return text, false
}

func isPunctOnly(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("。，、！？；：,.!?;:", r) {
			return false
		}
	}
	return true
}
