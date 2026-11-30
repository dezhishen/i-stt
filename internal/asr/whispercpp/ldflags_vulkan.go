//go:build whispercpp && !whispercpu

package whispercpp

/*
#cgo LDFLAGS: -L${SRCDIR}/../../../third_party/whisper.cpp/lib -lwhisper -lggml -lggml-vulkan -lggml-cpu -lggml-base -lvulkan -lstdc++ -lm -lpthread
*/
import "C"

// 默认（Vulkan）链接参数：ggml 静态库由 scripts/build-whisper.sh 统一收集到
// third_party/whisper.cpp/lib，因此这里只需相对 -L。
//
// 加 -tags whispercpu 可切换到无 Vulkan 的纯 CPU 构建。
