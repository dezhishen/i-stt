// Package asr 定义推理后端接口（DESIGN.md §10.2/§10.3）。
//
// 接口与具体实现分离，便于：
//   - HTTP 层与词典层在不链接 whisper.cpp 的情况下编译、测试
//   - 将来替换后端（whisper.cpp / OpenVINO / 远端服务）而不动服务层
package asr

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnavailable 表示推理后端不可用（未编译、设备不可用、模型加载失败）。
var ErrUnavailable = errors.New("asr backend unavailable")

// ErrTranscribe 表示单次推理失败。
var ErrTranscribe = errors.New("transcription failed")

// Options 是单次推理的可变参数。
type Options struct {
	// Language 是 ISO-639-1 语言码；空或 "auto" 表示自动检测。
	Language string
	// Prompt 是 initial_prompt（由词典 vocab 合成）。
	Prompt string
}

// Info 是后端的静态描述，用于 /health 与启动日志。
type Info struct {
	Device  string // 配置的推理设备（GPU / GPU.0 / CPU）
	Model   string // 模型文件绝对路径
	Backend string // 后端名称，例如 whisper.cpp(Vulkan)
}

// Backend 是一次加载、长期持有的推理后端。
type Backend interface {
	// Transcribe 输入 16kHz 单声道 float32 采样，返回模型原始文本。
	Transcribe(ctx context.Context, samples []float32, opts Options) (string, error)
	Info() Info
	Close() error
}

// DeviceDesc 是枚举到的计算设备。
type DeviceDesc struct {
	Name string
	Type string // CPU / GPU / ACCEL
	Desc string
}

// String 便于日志输出。
func (d DeviceDesc) String() string {
	if d.Desc == "" {
		return fmt.Sprintf("%s(%s)", d.Name, d.Type)
	}
	return fmt.Sprintf("%s(%s, %s)", d.Name, d.Type, d.Desc)
}
