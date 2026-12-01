package whispercpp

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
}
