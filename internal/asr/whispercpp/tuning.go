package whispercpp

// 关于耗时：whisper 永远按 30 秒窗口处理输入。
//
// mel 缓冲宽度是 2*audio_ctx 帧，默认 audio_ctx = 1500 → 3000 帧 = 30 秒。
// 也就是说 1.7 秒的语音和 30 秒的语音付同样的 encoder 代价，短语音的
// RTF 会难看到离谱（实测 Intel ADL-N 核显 + ggml-small：1.7s 音频约 7.7s）。
//
// 把 audio_ctx 压到"刚好覆盖本次音频"就能把 encoder 计算量按比例砍掉。
// whisper.cpp 只校验 audio_ctx 不超过模型上限，允许调小（`whisper.h`
// 里写着 "overwrite the audio context size (0 = use default)"）。
const (
	// MinAudioCtx 是最小上下文：约 0.64 秒，再小收益不明显且更容易受 padding 影响。
	MinAudioCtx = 64
	// samplesPerFrame 是 16kHz 下的 mel 帧步长（10ms）。
	samplesPerFrame = 160
	// audioCtxMargin 是余量：whisper 的 mel 有尾部 padding，留一点不吃亏。
	audioCtxMargin = 8
)

// AudioCtxFor 计算刚好覆盖 samples 个采样点所需的 encoder 上下文。
//
// modelCtx 是模型自身的上限（whisper_model_n_audio_ctx），<=0 表示未知、不做上限裁剪。
func AudioCtxFor(samples, modelCtx int) int {
	if samples <= 0 {
		return MinAudioCtx
	}
	frames := (samples + samplesPerFrame - 1) / samplesPerFrame // 需要的 mel 帧
	need := (frames + 1) / 2                                    // 缓冲宽度是 2*ctx
	need += need/10 + audioCtxMargin                            // 10% 余量
	if need < MinAudioCtx {
		need = MinAudioCtx
	}
	if modelCtx > 0 && need > modelCtx {
		need = modelCtx
	}
	return need
}
