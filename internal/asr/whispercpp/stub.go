//go:build !whispercpp

package whispercpp

import (
	"fmt"

	"github.com/dezhishen/i-stt/internal/asr"
)

// Devices 在没有 whisper.cpp 的构建中始终为空。
func Devices() []asr.DeviceDesc { return nil }

// SystemInfo 说明当前二进制不含推理后端。
func SystemInfo() string { return "whisper.cpp 未编入（需要 -tags whispercpp）" }

// New 总是返回 asr.ErrUnavailable，让服务在启动阶段显式失败而不是静默无能力。
func New(cfg Config) (asr.Backend, error) {
	return nil, fmt.Errorf("%w: 该二进制未启用 whispercpp 构建标签，请使用 `go build -tags whispercpp ./cmd/stt`", asr.ErrUnavailable)
}
