package asr

import "math"

// 静音裁切与音频体检。
//
// whisper 在"短语音 + 首尾静音/低能量"上很容易陷入重复循环（A A A …）：
// 微信语音消息常常带几百毫秒的头尾静音，先裁掉能直接消掉一大类循环。
//
// 这里不做完整 VAD，只用"相对峰值的能量门限"找首尾边界：
// 对单声道 16k float32 足够，而且零依赖、可测试。

const (
	// silenceMinThreshold 是绝对门限（约 -54 dBFS），防止整段极安静时把噪声当语音。
	silenceMinThreshold = 0.002
	// silenceRelative 是相对峰值门限：低于峰值 2%（约 -34 dB）算静音。
	silenceRelative = 0.02
	// silencePad 是裁切后保留的过渡采样点（100ms）。
	silencePad = 1600
	// keepAtLeast 是裁切后至少保留的长度（200ms）；比这还短就不裁了。
	keepAtLeast = 3200
)

// AudioStats 是音频体检结果，用于 debug 日志判断"这段音频值不值得送模型"。
type AudioStats struct {
	Samples  int
	Peak     float32
	RMS      float32
	Speech   int     // 高于门限的采样点数
	Ratio    float32 // Speech / Samples
	Duration float64 // 秒
}

// SilenceThreshold 返回该音频的静音门限。
func SilenceThreshold(samples []float32) float32 {
	var peak float32
	for _, s := range samples {
		if a := float32(math.Abs(float64(s))); a > peak {
			peak = a
		}
	}
	th := peak * silenceRelative
	if th < silenceMinThreshold {
		th = silenceMinThreshold
	}
	return th
}

// Stats 统计一段音频的能量特征。
func Stats(samples []float32, sampleRate int) AudioStats {
	st := AudioStats{Samples: len(samples)}
	if len(samples) == 0 || sampleRate <= 0 {
		return st
	}
	th := SilenceThreshold(samples)
	var sum float64
	for _, s := range samples {
		a := math.Abs(float64(s))
		if float32(a) > st.Peak {
			st.Peak = float32(a)
		}
		if float32(a) > th {
			st.Speech++
		}
		sum += a * a
	}
	st.RMS = float32(math.Sqrt(sum / float64(len(samples))))
	st.Ratio = float32(st.Speech) / float32(len(samples))
	st.Duration = float64(len(samples)) / float64(sampleRate)
	return st
}

// TrimSilence 去掉首尾静音，保留 100ms 过渡。
// 如果裁完比 200ms 还短，或者首尾都不需要裁，原样返回（返回的切片可能复用入参）。
func TrimSilence(samples []float32) []float32 {
	if len(samples) <= keepAtLeast {
		return samples
	}
	th := SilenceThreshold(samples)

	start := 0
	for start < len(samples) && float32(math.Abs(float64(samples[start]))) <= th {
		start++
	}
	end := len(samples) - 1
	for end > start && float32(math.Abs(float64(samples[end]))) <= th {
		end--
	}
	if start >= end {
		return samples // 整段静音：交给上层（模型会输出空/很短）
	}
	start -= silencePad
	if start < 0 {
		start = 0
	}
	end += silencePad
	if end >= len(samples) {
		end = len(samples) - 1
	}
	if end-start+1 < keepAtLeast {
		return samples
	}
	return samples[start : end+1]
}

// repeatGap 是拼接副本之间插入的静音（20ms），避免波形接缝产生咔哒声。
const repeatGap = 320

// RepeatToMin 把过短的音频重复拼接到至少 minDur 秒（最多 maxCopies 份）。
//
// 为什么这么做：whisper 的 no_speech 判定是在"整窗都是短语音"时最容易误杀，
// 放宽阈值等于允许它对真静音也编出文本（没有底线）；把同一段语音重复几遍
// 是保内容不失真的做法——输出会是 N 份同样的文本，由 CollapseRepeats 折叠回一份。
//
// 返回拼接后的样本与实际份数（1 表示没动）。
func RepeatToMin(samples []float32, minDur float64, sampleRate, maxCopies int) ([]float32, int) {
	if len(samples) == 0 || minDur <= 0 || sampleRate <= 0 || maxCopies < 2 {
		return samples, 1
	}
	dur := float64(len(samples)) / float64(sampleRate)
	if dur >= minDur {
		return samples, 1
	}
	copies := int(math.Ceil(minDur / dur))
	if copies > maxCopies {
		copies = maxCopies
	}
	if copies < 2 {
		return samples, 1
	}
	gap := make([]float32, repeatGap)
	out := make([]float32, 0, len(samples)*copies+len(gap)*(copies-1))
	for i := 0; i < copies; i++ {
		if i > 0 {
			out = append(out, gap...)
		}
		out = append(out, samples...)
	}
	return out, copies
}

// PadTo 把音频末尾补零到至少 minDur 秒；返回新切片与是否补过。
//
// whisper.cpp 对短于 1.0s 的输入直接不做处理（issue #39：mel 少于 100 帧即 return 0），
// 上游自己的提示也是 "consider padding the input audio with silence"。
// 补静音只是凑长度，不会伪造内容。
func PadTo(samples []float32, minDur float64, sampleRate int) ([]float32, bool) {
	if sampleRate <= 0 || minDur <= 0 {
		return samples, false
	}
	want := int(math.Ceil(minDur * float64(sampleRate)))
	if len(samples) >= want {
		return samples, false
	}
	out := make([]float32, want)
	copy(out, samples)
	return out, true
}
