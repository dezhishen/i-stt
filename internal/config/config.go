// Package config 集中解析所有可变项（DESIGN.md §6，需求 R4）。
//
// 原则：启动时一次性读环境变量，之后不再读取；任何非法配置都在启动阶段显式失败，
// 不做"探测 + 降级"。
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// defaultPrompt 是内置的中文领域提示词，可用 STT_PROMPT 覆盖。
const defaultPrompt = "以下是普通话的句子，请转写为简体中文。"

// defaultModelBaseURL 是 whisper.cpp 官方模型库（DESIGN.md §7.3）。
// 国内直连不稳定，可用 STT_MODEL_BASE_URL / STT_MODEL_URL 换成镜像。
const defaultModelBaseURL = "https://huggingface.co/ggerganov/whisper.cpp/resolve/main"

// Config 是服务的完整运行期配置。
type Config struct {
	// 数据目录：所有落盘内容固定在它下面，不再拿目录结构当配置项
	DataDir string // STT_DATA_DIR，默认 /data

	// 模型
	Model     string // STT_MODEL（默认 ggml-small.bin）
	ModelDir  string // STT_MODEL_DIR（高级：直接指定模型文件绝对路径）
	ModelPath string // 解析后的模型文件绝对路径

	// 模型自动下载（仅当没设 STT_MODEL_DIR 时生效）
	ModelAutoDownload bool   // STT_MODEL_AUTO_DOWNLOAD，默认 true
	ModelURL          string // STT_MODEL_URL：完整直链，优先级最高
	ModelBaseURL      string // STT_MODEL_BASE_URL：基地址，默认 whisper.cpp 官方源
	ModelSHA256       string // STT_MODEL_SHA256：可选，下完校验

	// 推理
	Device  string // STT_DEVICE: GPU / CPU / GPU.N
	Threads int    // STT_THREADS, 0 = 由后端决定
	// AudioCtx 是 encoder 上下文帧数（STT_AUDIO_CTX）；0 = 按音频长度自适应。
	AudioCtx int
	// TemperatureInc 是 whisper 温度回退的步长（STT_TEMPERATURE_INC）。
	// 0 = 不重试（单次解码，延迟可控）；>0 时噪声音频可能被反复重解。
	TemperatureInc float64
	// BestOf 是 t>0 时的采样候选数（STT_BEST_OF），默认 1。
	BestOf int
	// RetryTemperature 是重复循环时的重解温度（STT_RETRY_TEMPERATURE）。
	// 默认 0 = 关闭：折叠在解码后做，多跑一遍解码只会白白翻倍延迟
	//（实测 1.2s 音频 0.75s → 4.2s）。需要时再打开。
	RetryTemperature float64
	// NoSpeechThold 是 whisper 判"没人说话"的阈值（STT_NO_SPEECH_THOLD），默认 0.6。
	NoSpeechThold float64
	// MinSpeechSeconds 是短音频重复拼接的目标时长（STT_MIN_SPEECH_SECONDS），默认 1.2；
	// <=0 关闭重复拼接。
	MinSpeechSeconds float64
	// MinVoicedSeconds 是有效语音下限（STT_MIN_VOICED_SECONDS），默认 0.3；
	// 低于它直接返回空，避免模型编内容。
	MinVoicedSeconds float64

	// HTTP
	Bind string // STT_BIND
	Port string // STT_PORT

	// 词典
	DictCache int    // STT_DICT_CACHE：按需加载的 LRU 容量（分组数）
	Prompt    string // STT_PROMPT
	// DefaultGroups 是请求既没带 groups 也没带 app 时使用的分组（STT_DEFAULT_GROUPS）。
	// 留空则保持“不带分组 = 不启用词典”的老语义。
	DefaultGroups []string

	// 运行时目录
	LockPath string // STT_LOCK

	// 音频
	FFmpeg      string        // STT_FFMPEG
	SilkDecoder string        // STT_SILK_DECODER
	SilkRate    int           // STT_SILK_RATE
	MaxDuration time.Duration // STT_MAX_DURATION
	MaxUpload   int64         // STT_MAX_UPLOAD：内联上传音频的上限（字节）

	// 日志
	LogLevel     string        // STT_LOG
	LogFile      string        // STT_LOG_FILE（off/none/- 表示只写 stdout）
	LogMaxSize   int64         // STT_LOG_MAX_SIZE，单文件上限（字节）
	LogMaxBackup int           // STT_LOG_MAX_BACKUPS，保留份数
	LogMaxAge    time.Duration // STT_LOG_MAX_AGE，备份保留期
}

// Load 从环境变量构建配置，不校验文件系统。
func Load() (*Config, error) {
	c := &Config{
		DataDir:      env("STT_DATA_DIR", "/data"),
		Model:        env("STT_MODEL", "ggml-small.bin"),
		ModelDir:     env("STT_MODEL_DIR", ""),
		ModelURL:     env("STT_MODEL_URL", ""),
		ModelBaseURL: env("STT_MODEL_BASE_URL", defaultModelBaseURL),
		Device:       strings.ToUpper(env("STT_DEVICE", "GPU")),
		Bind:         env("STT_BIND", "127.0.0.1"),
		Port:         env("STT_PORT", "8788"),
		Prompt:       env("STT_PROMPT", defaultPrompt),
		LockPath:     env("STT_LOCK", "/tmp/stt-gpu-server.lock"),
		FFmpeg:       env("STT_FFMPEG", "ffmpeg"),
		SilkDecoder:  env("STT_SILK_DECODER", "silk_v3_decoder"),
		LogLevel:     strings.ToLower(env("STT_LOG", "info")),
	}
	c.LogFile = env("STT_LOG_FILE", filepath.Join(c.DataDir, "logs", "stt.log"))
	c.DefaultGroups = splitList(os.Getenv("STT_DEFAULT_GROUPS"))
	c.ModelSHA256 = strings.ToLower(strings.TrimSpace(env("STT_MODEL_SHA256", "")))

	var err error
	if c.ModelAutoDownload, err = envBool("STT_MODEL_AUTO_DOWNLOAD", true); err != nil {
		return nil, err
	}
	if c.ModelSHA256 != "" && !isSHA256Hex(c.ModelSHA256) {
		return nil, fmt.Errorf("config: STT_MODEL_SHA256 必须是 64 位十六进制摘要")
	}
	if c.ModelAutoDownload && c.ModelDir == "" {
		if !isHTTPURL(c.ModelDownloadURL(c.Model)) {
			return nil, fmt.Errorf("config: 模型自动下载地址不是 http(s) 链接: %q",
				c.ModelDownloadURL(c.Model))
		}
	}
	if c.DictCache, err = envInt("STT_DICT_CACHE", 64); err != nil {
		return nil, err
	}
	if c.DictCache <= 0 {
		return nil, fmt.Errorf("config: STT_DICT_CACHE 必须为正数（按需加载的分组上限）")
	}
	logSize, err := envInt("STT_LOG_MAX_SIZE", 10<<20)
	if err != nil {
		return nil, err
	}
	if logSize <= 0 {
		return nil, fmt.Errorf("config: STT_LOG_MAX_SIZE 必须为正数（字节）")
	}
	c.LogMaxSize = int64(logSize)
	if c.LogMaxBackup, err = envInt("STT_LOG_MAX_BACKUPS", 5); err != nil {
		return nil, err
	}
	logAge, err := envInt("STT_LOG_MAX_AGE", 7)
	if err != nil {
		return nil, err
	}
	c.LogMaxAge = time.Duration(logAge) * 24 * time.Hour
	if c.Threads, err = envInt("STT_THREADS", 0); err != nil {
		return nil, err
	}
	if c.AudioCtx, err = envInt("STT_AUDIO_CTX", 0); err != nil {
		return nil, err
	}
	if c.AudioCtx < 0 {
		return nil, fmt.Errorf("config: STT_AUDIO_CTX 不能为负（0 = 自适应）: %d", c.AudioCtx)
	}
	if c.TemperatureInc, err = envFloat("STT_TEMPERATURE_INC", 0); err != nil {
		return nil, err
	}
	if c.TemperatureInc < 0 {
		return nil, fmt.Errorf("config: STT_TEMPERATURE_INC 不能为负: %v", c.TemperatureInc)
	}
	if c.BestOf, err = envInt("STT_BEST_OF", 1); err != nil {
		return nil, err
	}
	if c.BestOf <= 0 {
		return nil, fmt.Errorf("config: STT_BEST_OF 必须为正: %d", c.BestOf)
	}
	if c.RetryTemperature, err = envFloat("STT_RETRY_TEMPERATURE", 0); err != nil {
		return nil, err
	}
	if c.RetryTemperature < 0 {
		return nil, fmt.Errorf("config: STT_RETRY_TEMPERATURE 不能为负: %v", c.RetryTemperature)
	}
	if c.NoSpeechThold, err = envFloat("STT_NO_SPEECH_THOLD", 0.6); err != nil {
		return nil, err
	}
	if c.NoSpeechThold < 0 || c.NoSpeechThold > 1 {
		return nil, fmt.Errorf("config: STT_NO_SPEECH_THOLD 必须在 0~1 之间: %v", c.NoSpeechThold)
	}
	if c.MinSpeechSeconds, err = envFloat("STT_MIN_SPEECH_SECONDS", 1.2); err != nil {
		return nil, err
	}
	if c.MinSpeechSeconds < 0 {
		return nil, fmt.Errorf("config: STT_MIN_SPEECH_SECONDS 不能为负: %v", c.MinSpeechSeconds)
	}
	if c.MinVoicedSeconds, err = envFloat("STT_MIN_VOICED_SECONDS", 0.3); err != nil {
		return nil, err
	}
	if c.MinVoicedSeconds < 0 {
		return nil, fmt.Errorf("config: STT_MIN_VOICED_SECONDS 不能为负: %v", c.MinVoicedSeconds)
	}
	if c.SilkRate, err = envInt("STT_SILK_RATE", 24000); err != nil {
		return nil, err
	}
	maxDur, err := envInt("STT_MAX_DURATION", 300)
	if err != nil {
		return nil, err
	}
	c.MaxDuration = time.Duration(maxDur) * time.Second
	maxUpload, err := envInt("STT_MAX_UPLOAD", 32<<20)
	if err != nil {
		return nil, err
	}
	if maxUpload <= 0 {
		return nil, fmt.Errorf("config: STT_MAX_UPLOAD 必须为正数（字节）")
	}
	c.MaxUpload = int64(maxUpload)

	if _, err := strconv.Atoi(c.Port); err != nil {
		return nil, fmt.Errorf("config: STT_PORT 必须是数字: %q", c.Port)
	}
	if _, err := ParseDevice(c.Device); err != nil {
		return nil, err
	}
	if c.Threads < 0 {
		return nil, fmt.Errorf("config: STT_THREADS 不能为负: %d", c.Threads)
	}
	if c.SilkRate <= 0 {
		return nil, fmt.Errorf("config: STT_SILK_RATE 必须为正: %d", c.SilkRate)
	}
	if c.MaxDuration <= 0 {
		return nil, fmt.Errorf("config: STT_MAX_DURATION 必须为正")
	}
	return c, nil
}

// 固定布局：目录结构不是配置项，只在 STT_DATA_DIR 下按固定名字放置。
const (
	modelsSubdir = "models"
	dictSubdir   = "dict"
)

// ModelsDir 返回模型目录：$STT_DATA_DIR/models。
func (c *Config) ModelsDir() string { return filepath.Join(c.DataDir, modelsSubdir) }

// DictDir 返回词典目录：$STT_DATA_DIR/dict。
func (c *Config) DictDir() string { return filepath.Join(c.DataDir, dictSubdir) }

// LegacyDictPath 是 v1 单文件词典的位置，存在时启动会自动迁移。
func (c *Config) LegacyDictPath() string {
	return filepath.Join(c.DictDir(), "stt-dict.json")
}

// ModelDownloadURL 返回模型下载地址：STT_MODEL_URL 优先，否则用
// STT_MODEL_BASE_URL 拼文件名（name 可以是文件名或路径，只取 basename）。
func (c *Config) ModelDownloadURL(name string) string {
	if c.ModelURL != "" {
		return c.ModelURL
	}
	base := strings.TrimRight(c.ModelBaseURL, "/")
	if base == "" {
		return ""
	}
	return base + "/" + url.PathEscape(filepath.Base(name))
}

// ResolveModelPath 按以下优先级解析模型文件：
// STT_MODEL_DIR > $STT_DATA_DIR/models/STT_MODEL。允许目标是目录（取其中唯一的模型文件）。
func (c *Config) ResolveModelPath() (string, error) {
	candidate := c.ModelDir
	if candidate == "" {
		candidate = filepath.Join(c.ModelsDir(), c.Model)
	}
	if !filepath.IsAbs(candidate) {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			return "", fmt.Errorf("config: 无法解析模型路径 %q: %w", candidate, err)
		}
		candidate = abs
	}

	st, err := os.Stat(candidate)
	if err != nil {
		return "", fmt.Errorf("config: 模型不存在: %s（放到 $STT_DATA_DIR/models/ 下，或用 STT_MODEL_DIR 直接指定）", candidate)
	}
	if !st.IsDir() {
		c.ModelPath = candidate
		return candidate, nil
	}

	// 目录：取唯一的模型文件（.bin/.gguf）。
	entries, err := os.ReadDir(candidate)
	if err != nil {
		return "", fmt.Errorf("config: 无法读取模型目录 %s: %w", candidate, err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".bin", ".gguf":
			files = append(files, filepath.Join(candidate, e.Name()))
		}
	}
	switch len(files) {
	case 0:
		return "", fmt.Errorf("config: 模型目录 %s 下没有 .bin/.gguf 模型文件", candidate)
	case 1:
		c.ModelPath = files[0]
		return files[0], nil
	default:
		sort.Strings(files)
		return "", fmt.Errorf("config: 模型目录 %s 下有多个模型文件，请用 STT_MODEL_DIR 指定具体文件: %s",
			candidate, strings.Join(files, ", "))
	}
}

// DialAddress 返回监听地址。
func (c *Config) DialAddress() string { return c.Bind + ":" + c.Port }

// BaseURL 返回本机访问地址（用于日志）。
func (c *Config) BaseURL() string {
	host := c.Bind
	if host == "0.0.0.0" || host == "::" || host == "" {
		host = "127.0.0.1"
	}
	return "http://" + host + ":" + c.Port
}

// DeviceKind 表示推理设备的类别。
type DeviceKind int

const (
	DeviceCPU DeviceKind = iota
	DeviceGPU
)

// Device 是解析后的设备描述。
type Device struct {
	Kind  DeviceKind
	Index int // 仅 GPU 有意义，对应 ggml 的 GPU 设备序号
	Raw   string
}

func (d Device) IsGPU() bool { return d.Kind == DeviceGPU }

// ParseDevice 解析 STT_DEVICE：GPU / GPU.0 / GPU.1 / CPU（大小写不敏感）。
func ParseDevice(s string) (Device, error) {
	raw := s
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return Device{}, fmt.Errorf("config: STT_DEVICE 不能为空（GPU / CPU / GPU.N）")
	}
	if s == "CPU" {
		return Device{Kind: DeviceCPU, Raw: raw}, nil
	}
	if s == "GPU" {
		return Device{Kind: DeviceGPU, Raw: raw}, nil
	}
	if strings.HasPrefix(s, "GPU.") {
		idx, err := strconv.Atoi(strings.TrimPrefix(s, "GPU."))
		if err != nil || idx < 0 {
			return Device{}, fmt.Errorf("config: 无法解析 STT_DEVICE=%q，期望 GPU / CPU / GPU.N", raw)
		}
		return Device{Kind: DeviceGPU, Index: idx, Raw: raw}, nil
	}
	return Device{}, fmt.Errorf("config: 未知的 STT_DEVICE=%q，期望 GPU / CPU / GPU.N", raw)
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("config: %s 必须是整数: %q", key, v)
	}
	return n, nil
}

// splitList 把 "a, b ,, c" 解析成 ["a","b","c"]。
func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// envBool 解析布尔开关：1/0、true/false、yes/no、on/off（大小写不敏感）。
func envBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "y":
		return true, nil
	case "0", "false", "no", "off", "n":
		return false, nil
	}
	return def, fmt.Errorf("config: %s 必须是布尔值(1/0, true/false): %q", key, v)
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// envFloat 解析浮点环境变量。
func envFloat(key string, def float64) (float64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0, fmt.Errorf("config: %s 必须是数字: %q", key, v)
	}
	return f, nil
}
