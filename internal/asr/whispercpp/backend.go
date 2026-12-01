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
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/dezhishen/i-stt/internal/asr"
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

	params := C.whisper_full_default_params(C.WHISPER_SAMPLING_GREEDY)
	params.print_special = false
	params.print_progress = false
	params.print_realtime = false
	params.print_timestamps = false
	params.translate = false
	params.suppress_blank = true
	params.no_context = true
	params.temperature = 0.0
	params.n_threads = C.int(b.threads)

	// 温度回退：whisper 默认 temperature_inc=0.2 + greedy.best_of=5。
	// 噪声音频上会反复重试 × 5 个候选，实测 1.7s 语音能拖到 58s
	// （2248 个 token × 17.8ms）。默认关掉重试，把延迟变成可预测的。
	params.temperature_inc = C.float(b.temperatureInc)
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

	if err := ctx.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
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
