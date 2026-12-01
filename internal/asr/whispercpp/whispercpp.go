// Package whispercpp 是 asr.Backend 的 whisper.cpp 实现。
//
// 本文件不参与构建标签，负责对外 API 与"可替换实现"的挂钩：
//   - 默认（不带 -tags whispercpp）是桩：启动时显式失败，不会假装能推理
//   - 带 -tags whispercpp 时，backend.go 在 init() 里把实现换成真正的 cgo 后端
//
// 这样做的原因：如果用 //go:build !whispercpp 写互补文件，任何构建配置下都会
// 有一个文件被排除，IDE/gopls 会一直提示 "excluded due to build tags"。
// 用"默认实现 + init 覆盖"就没有互补文件，两个变体能共存同一份源码树。
package whispercpp

import (
	"fmt"

	"github.com/dezhishen/i-stt/internal/asr"
)

// errNotBuilt 说明当前二进制没有编入 cgo 推理后端。
var errNotBuilt = fmt.Errorf(
	"%w: 该二进制未启用 whispercpp 构建标签，请使用 `go build -tags whispercpp ./cmd/stt`",
	asr.ErrUnavailable)

// 实现钩子，默认指向桩，由 backend.go 的 init() 覆盖。
var (
	newBackend  = func(Config) (asr.Backend, error) { return nil, errNotBuilt }
	listDevices = func() []asr.DeviceDesc { return nil }
	systemInfo  = func() string { return "whisper.cpp 未编入（需要 -tags whispercpp）" }
)

// New 创建推理后端。未编入 cgo 后端时返回 asr.ErrUnavailable，
// 让服务在启动阶段显式失败，而不是静默降级或崩溃。
func New(cfg Config) (asr.Backend, error) { return newBackend(cfg) }

// Devices 返回当前二进制可见的 ggml 计算设备。
func Devices() []asr.DeviceDesc { return listDevices() }

// SystemInfo 返回 whisper 自检信息，用于启动日志留证。
func SystemInfo() string { return systemInfo() }
