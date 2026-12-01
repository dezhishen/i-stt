package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	for _, k := range []string{"STT_DATA_DIR", "STT_MODEL", "STT_MODEL_DIR", "STT_DEVICE",
		"STT_PORT", "STT_BIND", "STT_DICT", "STT_PROMPT", "STT_LOCK", "STT_THREADS",
		"STT_MODEL_URL", "STT_MODEL_BASE_URL", "STT_MODEL_AUTO_DOWNLOAD", "STT_MODEL_SHA256",
		"STT_MAX_UPLOAD",
		"STT_LOG", "STT_LOG_FILE", "STT_LOG_MAX_SIZE", "STT_LOG_MAX_BACKUPS", "STT_LOG_MAX_AGE"} {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/data" || c.Device != "GPU" || c.Port != "8788" || c.Bind != "127.0.0.1" {
		t.Fatalf("默认值不对: %+v", c)
	}
	if c.ModelsDir() != filepath.Join("/data", "models") {
		t.Fatalf("ModelsDir = %q", c.ModelsDir())
	}
	if c.DictDir() != filepath.Join("/data", "dict") {
		t.Fatalf("DictDir = %q", c.DictDir())
	}
	if c.LegacyDictPath() != filepath.Join("/data", "dict", "stt-dict.json") {
		t.Fatalf("LegacyDictPath = %q", c.LegacyDictPath())
	}
	if c.DictCache != 64 {
		t.Fatalf("DictCache = %d", c.DictCache)
	}
	if c.LockPath != "/tmp/stt-gpu-server.lock" {
		t.Fatalf("LockPath = %q", c.LockPath)
	}
	if c.SilkRate != 24000 || c.MaxDuration.Seconds() != 300 {
		t.Fatalf("音频默认值不对: rate=%d max=%s", c.SilkRate, c.MaxDuration)
	}
	if c.LogLevel != "info" {
		t.Fatalf("LogLevel = %q", c.LogLevel)
	}
	if want := filepath.Join("/data", "logs", "stt.log"); c.LogFile != want {
		t.Fatalf("LogFile = %q, want %q", c.LogFile, want)
	}
	if c.LogMaxSize != 10<<20 || c.LogMaxBackup != 5 || c.LogMaxAge != 7*24*time.Hour {
		t.Fatalf("日志滚动默认值不对: size=%d backups=%d age=%s",
			c.LogMaxSize, c.LogMaxBackup, c.LogMaxAge)
	}
	if !c.ModelAutoDownload {
		t.Fatal("默认应该开启模型自动下载")
	}
	if c.MaxUpload != 32<<20 {
		t.Fatalf("MaxUpload = %d，期望 32MiB", c.MaxUpload)
	}
	if want := defaultModelBaseURL + "/ggml-small.bin"; c.ModelDownloadURL(c.Model) != want {
		t.Fatalf("ModelDownloadURL = %q, want %q", c.ModelDownloadURL(c.Model), want)
	}
}

func TestModelDownloadURL(t *testing.T) {
	t.Setenv("STT_MODEL_URL", "https://mirror.example/ggml-small.bin")
	t.Setenv("STT_MODEL_BASE_URL", "https://mirror.example/base")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ModelDownloadURL("ggml-small.bin"); got != "https://mirror.example/ggml-small.bin" {
		t.Fatalf("STT_MODEL_URL 应该优先: %q", got)
	}
	t.Setenv("STT_MODEL_URL", "")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ModelDownloadURL("/data/models/ggml-medium.bin"); got != "https://mirror.example/base/ggml-medium.bin" {
		t.Fatalf("应该用 basename 拼基地址: %q", got)
	}
}

func TestModelAutoDownloadCanBeDisabled(t *testing.T) {
	t.Setenv("STT_MODEL_AUTO_DOWNLOAD", "off")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ModelAutoDownload {
		t.Fatal("STT_MODEL_AUTO_DOWNLOAD=off 应该关掉自动下载")
	}
}

func TestLoadRejectsBadModelSettings(t *testing.T) {
	t.Setenv("STT_MODEL_AUTO_DOWNLOAD", "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("非法布尔值应该报错")
	}
	t.Setenv("STT_MODEL_AUTO_DOWNLOAD", "1")
	t.Setenv("STT_MODEL_SHA256", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("非法 sha256 应该报错")
	}
	t.Setenv("STT_MODEL_SHA256", "")
	t.Setenv("STT_MODEL_URL", "ftp://example/x.bin")
	if _, err := Load(); err == nil {
		t.Fatal("非 http(s) 下载地址应该报错")
	}
}

func TestLogOverrides(t *testing.T) {
	t.Setenv("STT_LOG_FILE", "off")
	t.Setenv("STT_LOG_MAX_SIZE", "1048576")
	t.Setenv("STT_LOG_MAX_BACKUPS", "2")
	t.Setenv("STT_LOG_MAX_AGE", "1")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.LogFile != "off" {
		t.Fatalf("LogFile = %q", c.LogFile)
	}
	if c.LogMaxSize != 1<<20 || c.LogMaxBackup != 2 || c.LogMaxAge != 24*time.Hour {
		t.Fatalf("日志滚动覆盖值不对: size=%d backups=%d age=%s",
			c.LogMaxSize, c.LogMaxBackup, c.LogMaxAge)
	}
}

func TestLoadRejectsBadLogSize(t *testing.T) {
	t.Setenv("STT_LOG_MAX_SIZE", "0")
	if _, err := Load(); err == nil {
		t.Fatal("STT_LOG_MAX_SIZE=0 应该报错")
	}
}

func TestParseDevice(t *testing.T) {
	cases := []struct {
		in    string
		gpu   bool
		index int
		bad   bool
	}{
		{in: "GPU", gpu: true},
		{in: "gpu", gpu: true},
		{in: "GPU.0", gpu: true, index: 0},
		{in: "GPU.1", gpu: true, index: 1},
		{in: "CPU", gpu: false},
		{in: "cpu", gpu: false},
		{in: "NPU", bad: true},
		{in: "GPU.x", bad: true},
		{in: "", bad: true},
	}
	for _, c := range cases {
		d, err := ParseDevice(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("ParseDevice(%q) 期望报错", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDevice(%q) 意外报错: %v", c.in, err)
			continue
		}
		if d.IsGPU() != c.gpu || d.Index != c.index {
			t.Errorf("ParseDevice(%q) = %+v", c.in, d)
		}
	}
}

func TestResolveModelPathPrecedence(t *testing.T) {
	dataDir := t.TempDir()
	modelsDir := filepath.Join(dataDir, "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(modelsDir, "ggml-tiny.bin")
	if err := os.WriteFile(model, []byte("ggml"), 0o644); err != nil {
		t.Fatal(err)
	}

	// STT_MODEL_DIR 优先
	c := &Config{DataDir: t.TempDir(), Model: "nope.bin", ModelDir: model}
	got, err := c.ResolveModelPath()
	if err != nil || got != model {
		t.Fatalf("got %q err %v", got, err)
	}

	// 默认布局：$STT_DATA_DIR/models/<STT_MODEL>
	c = &Config{DataDir: dataDir, Model: "ggml-tiny.bin"}
	if got, err = c.ResolveModelPath(); err != nil || got != model {
		t.Fatalf("got %q err %v", got, err)
	}

	// 目录形式：唯一模型文件
	c = &Config{ModelDir: modelsDir}
	if got, err = c.ResolveModelPath(); err != nil || got != model {
		t.Fatalf("目录形式 got %q err %v", got, err)
	}

	// 不存在
	c = &Config{DataDir: dataDir, Model: "missing.bin"}
	if _, err = c.ResolveModelPath(); err == nil {
		t.Fatal("期望报告模型不存在")
	}
}

func TestResolveModelPathAmbiguousDir(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.bin", "b.bin"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("ggml"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := &Config{ModelDir: dir}
	if _, err := c.ResolveModelPath(); err == nil {
		t.Fatal("目录里有多个模型时应当要求显式指定")
	}
}

func TestLoadRejectsBadPort(t *testing.T) {
	t.Setenv("STT_PORT", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("非法端口应报错")
	}
}

func TestDefaultGroupsFromEnv(t *testing.T) {
	t.Setenv("STT_DEFAULT_GROUPS", " home , work ,, ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.DefaultGroups) != 2 || c.DefaultGroups[0] != "home" || c.DefaultGroups[1] != "work" {
		t.Fatalf("DefaultGroups = %v", c.DefaultGroups)
	}

	t.Setenv("STT_DEFAULT_GROUPS", "")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.DefaultGroups) != 0 {
		t.Fatalf("未配置时 DefaultGroups 应为空，得到 %v", c.DefaultGroups)
	}
}

func TestLoadRejectsBadUploadLimit(t *testing.T) {
	t.Setenv("STT_MAX_UPLOAD", "0")
	if _, err := Load(); err == nil {
		t.Fatal("STT_MAX_UPLOAD=0 应该报错")
	}
}

func TestDecodeKnobsDefaults(t *testing.T) {
	t.Setenv("STT_TEMPERATURE_INC", "")
	t.Setenv("STT_BEST_OF", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TemperatureInc != 0 || c.BestOf != 1 || c.RetryTemperature != 0.3 {
		t.Fatalf("默认值不对: inc=%v best_of=%d retry=%v", c.TemperatureInc, c.BestOf, c.RetryTemperature)
	}

	t.Setenv("STT_TEMPERATURE_INC", "0.2")
	t.Setenv("STT_BEST_OF", "5")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TemperatureInc != 0.2 || c.BestOf != 5 {
		t.Fatalf("覆盖值不对: inc=%v best_of=%d", c.TemperatureInc, c.BestOf)
	}

	t.Setenv("STT_TEMPERATURE_INC", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("非法的 STT_TEMPERATURE_INC 应该报错")
	}
	t.Setenv("STT_TEMPERATURE_INC", "0")
	t.Setenv("STT_BEST_OF", "0")
	if _, err := Load(); err == nil {
		t.Fatal("STT_BEST_OF=0 应该报错")
	}
}

func TestNoSpeechThold(t *testing.T) {
	t.Setenv("STT_NO_SPEECH_THOLD", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.NoSpeechThold != 0.6 {
		t.Fatalf("默认应该是 whisper 的 0.6，得到 %v", c.NoSpeechThold)
	}
	if c.MinSpeechSeconds != 1.2 {
		t.Fatalf("MinSpeechSeconds 默认应为 1.2，得到 %v", c.MinSpeechSeconds)
	}

	t.Setenv("STT_NO_SPEECH_THOLD", "1")
	if c, err = Load(); err != nil || c.NoSpeechThold != 1 {
		t.Fatalf("允许设到 1: %v %v", c, err)
	}

	t.Setenv("STT_NO_SPEECH_THOLD", "1.5")
	if _, err := Load(); err == nil {
		t.Fatal("超出 0~1 应该报错")
	}
}

func TestMinVoicedSeconds(t *testing.T) {
	t.Setenv("STT_MIN_VOICED_SECONDS", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MinVoicedSeconds != 0.3 {
		t.Fatalf("默认应为 0.3，得到 %v", c.MinVoicedSeconds)
	}
	t.Setenv("STT_MIN_VOICED_SECONDS", "0")
	if c, err = Load(); err != nil || c.MinVoicedSeconds != 0 {
		t.Fatalf("0 = 关闭，应允许: %v %v", c, err)
	}
	t.Setenv("STT_MIN_VOICED_SECONDS", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("负数应该报错")
	}
}
