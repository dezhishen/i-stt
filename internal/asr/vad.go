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
