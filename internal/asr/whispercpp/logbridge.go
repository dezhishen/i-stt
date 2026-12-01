//go:build whispercpp

package whispercpp

// 这个文件只负责把 whisper/ggml 的日志接进 slog。
//
// 用了 //export，所以本文件的 cgo 前导块里不能有定义（cgo 限制），
// 回调的桥接函数放在 backend.go 的 preamble 里。

/*
 */
import "C"

import (
	"log/slog"
	"strings"
	"sync/atomic"
	"unsafe"
)

// ggml 的日志等级（与 ggml.h 里的 enum ggml_log_level 一致）。
const (
	ggmlLogNone  = 0
	ggmlLogDebug = 1
	ggmlLogInfo  = 2
	ggmlLogWarn  = 3
	ggmlLogError = 4
	ggmlLogCont  = 5
)

// whisperLogger 在后端构造时注入；没注入就什么都不做（保持默认 stderr 行为）。
var whisperLogger atomic.Pointer[slog.Logger]

//export sttWhisperLog
func sttWhisperLog(level C.int, text *C.char, _ unsafe.Pointer) {
	logger := whisperLogger.Load()
	if logger == nil || text == nil {
		return
	}
	msg := strings.TrimRight(C.GoString(text), "\r\n")
	if msg == "" {
		return
	}
	switch int(level) {
	case ggmlLogError:
		logger.Error("whisper 报错", "text", msg)
	case ggmlLogWarn:
		logger.Warn("whisper 警告", "text", msg)
	default: // DEBUG / INFO / CONT 都归到 debug，避免污染 info 级日志
		logger.Debug("whisper", "text", msg)
	}
}
