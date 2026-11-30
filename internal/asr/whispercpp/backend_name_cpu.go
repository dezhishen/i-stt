//go:build whispercpp && whispercpu

package whispercpp

// backendName 返回用于 /health 与日志的后端描述。
func backendName() string { return "whisper.cpp (CPU, build tag whispercpu)" }
