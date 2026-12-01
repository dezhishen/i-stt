//go:build whispercpp

// Package whispercpp 是 asr.Backend 的 whisper.cpp 实现（DESIGN.md §10.2/§10.3）。
//
// 设计约束：
//   - R2：走 Vulkan 后端，在 Intel iGPU 上推理
//   - R3：不做静默 CPU 回退。启动时枚举 ggml 设备，请求 GPU 却拿不到 GPU
//     设备就直接失败，绝不让 whisper 自己偷偷跑 CPU
//   - 单实例串行推理（whisper_context 非线程安全）
package whispercpp

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/dezhishen/i-stt/internal/asr"
	"github.com/dezhishen/i-stt/internal/audio"
)

/*
#cgo CFLAGS: -I${SRCDIR}/../../../third_party/whisper.cpp/include -I${SRCDIR}/../../../third_party/whisper.cpp/ggml/include
#cgo LDFLAGS: -L${SRCDIR}/../../../third_party/whisper.cpp/lib -lwhisper -lggml -lggml-vulkan -lggml-cpu -lggml-base -lvulkan -lstdc++ -lm -lpthread

#include <stdlib.h>
#include <stdbool.h>
#include <ggml-backend.h>
#include <whisper.h>

static inline int stt_device_count(void) {
	return (int) ggml_backend_dev_count();
}

static inline const char * stt_device_name(int i) {
	ggml_backend_dev_t d = ggml_backend_dev_get((size_t) i);
	return d ? ggml_backend_dev_name(d) : "";
}

static inline int stt_device_type(int i) {
	ggml_backend_dev_t d = ggml_backend_dev_get((size_t) i);
	return d ? (int) ggml_backend_dev_type(d) : -1;
}

static inline const char * stt_device_desc(int i) {
	static struct ggml_backend_dev_props props;
	ggml_backend_dev_t d = ggml_backend_dev_get((size_t) i);
	if (!d) {
		return "";
	}
	ggml_backend_dev_get_props(d, &props);
	return props.description ? props.description : "";
}

static inline const char * stt_system_info(void) {
	return whisper_print_system_info();
}

// 日志桥：whisper/ggml 默认直接写 stderr，拿不到结构化字段，也不会进滚动日志。
// 开 debug 时换成回调，统一进 slog。
extern void sttWhisperLog(int level, const char * text, void * user_data);

static void stt_log_bridge(enum ggml_log_level level, const char * text, void * user_data) {
	sttWhisperLog((int) level, text, user_data);
}

static inline void stt_install_log_bridge(void) {
	whisper_log_set(stt_log_bridge, NULL);
}
*/
import "C"

// deviceTypeName 把 ggml 设备类型枚举映射成可读字符串。
// 只映射 whisper.cpp 依赖的三种（CPU / GPU / ACCEL），避免跟随上游枚举变动。
func deviceTypeName(t int) string {
	switch t {
	case int(C.GGML_BACKEND_DEVICE_TYPE_CPU):
		return "CPU"
	case int(C.GGML_BACKEND_DEVICE_TYPE_GPU):
		return "GPU"
	case int(C.GGML_BACKEND_DEVICE_TYPE_ACCEL):
		return "ACCEL"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", t)
	}
}

// devices 枚举当前二进制可见的 ggml 计算设备。
func devices() []asr.DeviceDesc {
	n := int(C.stt_device_count())
	out := make([]asr.DeviceDesc, 0, n)
	for i := 0; i < n; i++ {
		ci := C.int(i)
		out = append(out, asr.DeviceDesc{
			Name: C.GoString(C.stt_device_name(ci)),
			Type: deviceTypeName(int(C.stt_device_type(ci))),
			Desc: C.GoString(C.stt_device_desc(ci)),
		})
	}
	return out
}

// sysInfo 返回 whisper 自己报告的编译/设备信息，用于启动日志留证。
func sysInfo() string { return strings.TrimSpace(C.GoString(C.stt_system_info())) }

// backendName 是后端描述，用于 /health 与日志。
const backendName = "whisper.cpp (Vulkan)"

// Backend 是 whisper.cpp 推理后端。
type Backend struct {
	ctx     *C.struct_whisper_context
	info    asr.Info
	threads int
	// audioCtx 是用户指定的 encoder 上下文；0 = 按音频长度自适应。
	audioCtx int
	// modelAudioCtx 是模型支持的上限（whisper_model_n_audio_ctx）。
	modelAudioCtx int
	// debug 为 true 时，在每次转写后打印 whisper 自己的耗时拆解。
	debug bool
	// temperatureInc / bestOf 控制 whisper 的温度回退重试。
	temperatureInc float64
	bestOf         int
	// retryTemp 是检测到重复循环时的重解温度（<=0 关闭）。
	retryTemp float64
	// noSpeechThold 是 whisper 判"没人说话"的阈值（默认 0.6，越大越不容易丢段）。
	noSpeechThold float64
	// minSpeechDur 是重复拼接的目标时长（秒），<=0 关闭。
	minSpeechDur float64
	// minVoicedSec 是"有效语音"下限：低于它直接返回空，不让模型编。
	minVoicedSec float64
	log          *slog.Logger

	mu     sync.Mutex
	closed bool
}

// init 把对外 API 的实现换成真正的 cgo 后端（whispercpp.go 里默认是桩）。
func init() {
	newBackend = newBackendImpl
	listDevices = devices
	systemInfo = sysInfo
}

// newBackendImpl 加载模型。设备不可用时返回 asr.ErrUnavailable，不做降级。
func newBackendImpl(cfg Config) (asr.Backend, error) {
	if cfg.ModelPath == "" {
		return nil, fmt.Errorf("%w: 未指定模型路径", asr.ErrUnavailable)
	}

	found := devices()
	if cfg.UseGPU {
		var gpus []asr.DeviceDesc
		for _, d := range found {
			if d.Type == "GPU" {
				gpus = append(gpus, d)
			}
		}
		if len(gpus) == 0 {
			return nil, fmt.Errorf("%w: STT_DEVICE=%s 要求 GPU，但可用设备只有 %v（不会降级到 CPU）",
				asr.ErrUnavailable, cfg.DeviceLabel, found)
		}
		if cfg.GPUIndex >= len(gpus) {
			return nil, fmt.Errorf("%w: 请求 GPU.%d，但只有 %d 个 GPU 设备: %v",
				asr.ErrUnavailable, cfg.GPUIndex, len(gpus), gpus)
		}
	}

	threads := cfg.Threads
	if threads <= 0 {
		threads = runtime.NumCPU()
		if threads > 4 {
			threads = 4
		}
	}

	cparams := C.whisper_context_default_params()
	cparams.use_gpu = C.bool(cfg.UseGPU)
	cparams.gpu_device = C.int(cfg.GPUIndex)

	cPath := C.CString(cfg.ModelPath)
	defer C.free(unsafe.Pointer(cPath))

	ctx := C.whisper_init_from_file_with_params(cPath, cparams)
	if ctx == nil {
		return nil, fmt.Errorf("%w: 加载模型失败: %s", asr.ErrUnavailable, cfg.ModelPath)
	}

	b := &Backend{
		ctx:            ctx,
		threads:        threads,
		audioCtx:       cfg.AudioCtx,
		modelAudioCtx:  int(C.whisper_model_n_audio_ctx(ctx)),
		debug:          cfg.Debug,
		temperatureInc: cfg.TemperatureInc,
		bestOf:         cfg.BestOf,
		retryTemp:      cfg.RetryTemperature,
		noSpeechThold:  cfg.NoSpeechThold,
		minSpeechDur:   cfg.MinSpeechSeconds,
		minVoicedSec:   cfg.MinVoicedSeconds,
		log:            cfg.Log,
		info: asr.Info{
			Device:  cfg.DeviceLabel,
			Model:   cfg.ModelPath,
			Backend: backendName,
		},
	}

	// 只有开 debug 才接管 whisper 的日志：否则保持它写 stderr 的原行为，
	// 免得 info 级日志里多出十几行模型加载细节。
	if cfg.Debug && cfg.Log != nil {
		whisperLogger.Store(cfg.Log.With("component", "whisper"))
		C.stt_install_log_bridge()
	}
	return b, nil
}

// Info 实现 asr.Backend。
func (b *Backend) Info() asr.Info { return b.info }

// Transcribe 实现 asr.Backend。ctx 只保证在调用前后生效：whisper_full 本身
// 不可中断，因此单次推理必须跑完（这也是服务串行化的原因之一）。
func (b *Backend) Transcribe(ctx context.Context, samples []float32, opts asr.Options) (string, error) {
	if len(samples) == 0 {
		return "", fmt.Errorf("%w: 空音频", asr.ErrTranscribe)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", fmt.Errorf("%w: 后端已关闭", asr.ErrUnavailable)
	}

	// 首尾静音是重复循环最常见的诱因（微信语音常带几百毫秒静音），先裁掉。
	origDur := float64(len(samples)) / float64(audio.TargetRate)
	trimmed := asr.TrimSilence(samples)
	stats := asr.Stats(trimmed, audio.TargetRate)
	if b.debug {
		b.logDebug("音频体检",
			"dur", fmt.Sprintf("%.2f", origDur),
			"after_trim", fmt.Sprintf("%.2f", stats.Duration),
			"peak", fmt.Sprintf("%.3f", stats.Peak),
			"rms", fmt.Sprintf("%.3f", stats.RMS),
			"speech_ratio", fmt.Sprintf("%.2f", stats.Ratio))
	}
	if len(trimmed) == 0 {
		return "", nil
	}
	// 有效语音太短时不让模型硬猜：它会编出"词:词:词…"这类幻觉，比空结果更危险，
	// 因为上层会把幻觉当真实内容送进对话。空结果至少能被判成"没听到"。
	voiced := stats.Duration * float64(stats.Ratio)
	if b.minVoicedSec > 0 && voiced < b.minVoicedSec {
		b.logWarn("有效语音过短，直接返回空",
			"dur", fmt.Sprintf("%.2f", stats.Duration),
			"voiced", fmt.Sprintf("%.2f", voiced),
			"threshold", b.minVoicedSec)
		return "", nil
	}
	// 有效语音太短时重复拼接：whisper 会把"整窗都是短语音"判成 no_speech 整段丢弃。
	// 放宽阈值等于允许它对真静音编文本（没有底线），重复同一段则是保内容的做法：
	// 输出会是 N 份同样的文本，下面由 CollapseRepeats 压回一份。
	pcm, copies := trimmed, 1
	if stats.Ratio >= minSpeechRatio {
		pcm, copies = asr.RepeatToMin(trimmed, b.minSpeechDur, audio.TargetRate, maxRepeatCopies)
	}
	if copies > 1 {
		b.logDebug("有效语音偏短，重复拼接后再识别",
			"from", fmt.Sprintf("%.2f", stats.Duration),
			"to", fmt.Sprintf("%.2f", float64(len(pcm))/float64(audio.TargetRate)),
			"copies", copies)
	}
	// whisper 硬性要求 ≥1s（whisper.cpp issue #39：少于 100 帧 mel 直接 return 0，
	// 一个字都不出）。补静音不会伪造内容，也是上游自己建议的做法。
	// 目标留 100ms 余量：1.00s 的样本只有 99 帧 mel，仍会触发 "input is too short"。
	if padded, ok := asr.PadTo(pcm, whisperPadTarget, audio.TargetRate); ok {
		b.logDebug("补静音到 whisper 最小输入时长",
			"from", fmt.Sprintf("%.2f", float64(len(pcm))/float64(audio.TargetRate)),
			"to", fmt.Sprintf("%.2f", whisperPadTarget))
		pcm = padded
	}
	dur := float64(len(pcm)) / float64(audio.TargetRate)
	// 每段的 token 上限：正常情况下够用，循环时能把"438 步、1047 字"截住。
	maxTokens := 32 + int(dur*16)

	text, err := b.runFull(pcm, opts, 0.0, maxTokens, b.noSpeechThold)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// 重复循环：用一次更高的 temperature 重解，跳出循环。
	// whisper 自带的温度回退也能做到，但它的代价不受控（5 候选 × 多次重试），
	// 这里只在"确实循环了"的时候付一次钱。
	if copies == 1 && b.retryTemp > 0 && LooksLooped(text, dur) {
		b.logDebug("检测到重复循环，升温重解",
			"temp", b.retryTemp, "chars", len([]rune(text)),
			"speech_ratio", fmt.Sprintf("%.2f", stats.Ratio))
		if retry, rerr := b.runFull(pcm, opts, b.retryTemp, maxTokens, b.noSpeechThold); rerr == nil {
			// 只在重解确实更干净时采纳
			if len([]rune(retry)) < len([]rune(text)) {
				text = retry
			}
		}
	}

	// 折叠：重复拼接必然产生 N 份文本，所以 copies>1 时无条件试；
	// 否则只在 LooksLooped 判定循环时试。
	//
	// 两套规则各管一类：
	//   CollapseRepeats     —— 整段由同一个块精确平铺（无标点）
	//   CollapseNearRepeats —— 块长度不一致 / 标点不同（"你好啊!你好!你好!"）
	if copies > 1 || LooksLooped(text, dur) {
		if collapsed, changed := CollapseRepeats(text); changed {
			b.logDebug("输出循环，已精确折叠", "from", len([]rune(text)), "to", len([]rune(collapsed)))
			text = collapsed
		} else if collapsed, changed := CollapseNearRepeats(text); changed {
			b.logDebug("输出循环，已近似折叠", "from", len([]rune(text)), "to", len([]rune(collapsed)))
			text = collapsed
		}
	}

	// 还是空：不靠放宽 no_speech 去"逼"出文本（那等于允许它对真静音编内容），
	// 只把事实写进日志，让调用方知道是"没听清"而不是"没说话"。
	text = asr.SanitizeUTF8(strings.TrimSpace(text))
	if text == "" && stats.Ratio >= minSpeechRatio {
		b.logWarn("音频有语音但模型没有输出",
			"dur", fmt.Sprintf("%.2f", stats.Duration),
			"copies", copies,
			"speech_ratio", fmt.Sprintf("%.2f", stats.Ratio),
			"hint", "有效语音太短时 whisper 会判 no_speech；可调 STT_MIN_SPEECH_SECONDS 或换更大模型")
	}
	return text, nil
}

// runFull 跑一次 whisper_full，返回拼接后的文本。
// 调用方必须已持有 b.mu。
func (b *Backend) runFull(samples []float32, opts asr.Options, temperature float64, maxTokens int, noSpeech float64) (string, error) {
	params := C.whisper_full_default_params(C.WHISPER_SAMPLING_GREEDY)
	params.print_special = false
	params.print_progress = false
	params.print_realtime = false
	params.print_timestamps = false
	params.translate = false
	params.suppress_blank = true
	params.no_context = true
	params.temperature = C.float(temperature)
	params.n_threads = C.int(b.threads)

	// 温度回退：whisper 默认 temperature_inc=0.2 + greedy.best_of=5。
	// 噪声音频上会反复重试 × 5 个候选，实测 1.7s 语音能拖到 58s
	// （2248 个 token × 17.8ms）。默认关掉重试，把延迟变成可预测的；
	// 重复循环由 Transcribe 里的单次重解兜底。
	params.temperature_inc = C.float(b.temperatureInc)
	if maxTokens > 0 {
		params.max_tokens = C.int(maxTokens)
	}
	// no_speech_thold 决定"这段到底有没有人说话"：概率超过它就整段丢弃（返回空）。
	// 默认 0.6 对不足 1 秒的语音太严，可以放宽甚至设 1.0 强制出字。
	if noSpeech > 0 {
		params.no_speech_thold = C.float(noSpeech)
	}
	if b.bestOf > 0 {
		params.greedy.best_of = C.int(b.bestOf)
	}

	// whisper 默认按 30 秒窗口算，短音频的 encoder 开销是白付的。
	// 按实际长度收窄 audio_ctx（STT_AUDIO_CTX 给了就用给的）。
	audioCtx := b.audioCtx
	if audioCtx <= 0 {
		audioCtx = AudioCtxFor(len(samples), b.modelAudioCtx)
	}
	if b.modelAudioCtx > 0 && audioCtx > b.modelAudioCtx {
		audioCtx = b.modelAudioCtx
	}
	params.audio_ctx = C.int(audioCtx)

	if lang := strings.TrimSpace(opts.Language); lang != "" && !strings.EqualFold(lang, "auto") {
		cLang := C.CString(lang)
		defer C.free(unsafe.Pointer(cLang))
		params.language = cLang
	}
	if p := strings.TrimSpace(opts.Prompt); p != "" {
		cPrompt := C.CString(p)
		defer C.free(unsafe.Pointer(cPrompt))
		params.initial_prompt = cPrompt
	}

	rc := C.whisper_full(b.ctx, params, (*C.float)(&samples[0]), C.int(len(samples)))
	if rc != 0 {
		return "", fmt.Errorf("%w: whisper_full 返回 %d", asr.ErrTranscribe, int(rc))
	}
	if b.debug {
		// whisper 自己的拆分：t_mel / t_encode / t_decode / total
		C.whisper_print_timings(b.ctx)
	}

	n := int(C.whisper_full_n_segments(b.ctx))
	var sb strings.Builder
	for i := 0; i < n; i++ {
		sb.WriteString(C.GoString(C.whisper_full_get_segment_text(b.ctx, C.int(i))))
	}
	if b.debug {
		// no_speech 高 = 模型认为这段根本没人说话；这是判"是不是音频被解坏了"的关键指标
		lo, hi := 1.0, 0.0
		for i := 0; i < n; i++ {
			p := float64(C.whisper_full_get_segment_no_speech_prob(b.ctx, C.int(i)))
			if p < lo {
				lo = p
			}
			if p > hi {
				hi = p
			}
		}
		b.logDebug("whisper 段落统计",
			"segments", n,
			"audio_ctx", int(params.audio_ctx),
			"max_tokens", maxTokens,
			"no_speech_min", fmt.Sprintf("%.2f", lo),
			"no_speech_max", fmt.Sprintf("%.2f", hi))
	}
	// whisper 的 token 是字节级 BPE，max_tokens 可能切在多字节字符中间，
	// 直接返回会在 JSON 里变成 U+FFFD，所以先回退到合法字符边界。
	return asr.SanitizeUTF8(strings.TrimSpace(sb.String())), nil
}

// Close 释放模型上下文，可重复调用。
func (b *Backend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	if b.ctx != nil {
		C.whisper_free(b.ctx)
		b.ctx = nil
	}
	return nil
}

// logDebug / logWarn 只在有 logger 时打日志，避免 nil 判断散落各处。
func (b *Backend) logDebug(msg string, args ...any) {
	if b.log != nil {
		b.log.Debug(msg, args...)
	}
}

func (b *Backend) logWarn(msg string, args ...any) {
	if b.log != nil {
		b.log.Warn(msg, args...)
	}
}
