package whispercpp

import "log/slog"

// Config 是 whisper.cpp 后端的启动配置。
type Config struct {
	// ModelPath 是 ggml / gguf 模型文件的绝对路径。
	ModelPath string
	// DeviceLabel 是回显给客户端的设备名（STT_DEVICE 原值）。
	DeviceLabel string
	// UseGPU 为 true 时强制走 GPU 后端；为 false 时走 CPU。
	UseGPU bool
	// GPUIndex 是 GPU 设备序号（对应 STT_DEVICE=GPU.N）。
	GPUIndex int
	// Threads <= 0 时自动取值。
	Threads int
	// AudioCtx 是 encoder 上下文帧数（STT_AUDIO_CTX）。
	// <= 0 表示按音频长度自适应（见 tuning.go），小音频能快一个数量级。
	AudioCtx int
	// Log 用于接收 whisper/ggml 自己的日志（仅 Debug=true 时接管）。
	Log *slog.Logger
	// TemperatureInc 是 whisper 温度回退步长；0 = 不重试。
	TemperatureInc float64
	// BestOf 是 t>0 时的采样候选数。
	BestOf int
	// RetryTemperature 是检测到重复循环后的重解温度；<=0 关闭。
	RetryTemperature float64
	// NoSpeechThold 是 whisper 判"没人说话"的阈值，默认 0.6。
	NoSpeechThold float64
	// MinSpeechSeconds 是重复拼接的目标时长（秒）；<=0 关闭重复。
	MinSpeechSeconds float64
	// MinVoicedSeconds 是有效语音下限（秒）；低于它直接返回空，不让模型编。
	MinVoicedSeconds float64
	// Debug 为 true 时把 whisper 日志接进 slog，并在每次转写后打印
	// whisper 自己的耗时拆解（t_encode / t_decode）。
	Debug bool
}
