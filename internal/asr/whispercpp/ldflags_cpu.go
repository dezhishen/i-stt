//go:build whispercpp && whispercpu

package whispercpp

/*
#cgo LDFLAGS: -L${SRCDIR}/../../../third_party/whisper.cpp/lib -lwhisper -lggml -lggml-cpu -lggml-base -lstdc++ -lm -lpthread
*/
import "C"

// 纯 CPU 构建（无 Vulkan），用于没有 Vulkan SDK 的开发机。
// 注意：这与 DESIGN.md 的 R2 相冲突，生产镜像禁止使用。
