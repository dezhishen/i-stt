package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaults(t *testing.T) {
	for _, k := range []string{"STT_MODELS_DIR", "STT_MODEL", "STT_MODEL_DIR", "STT_DEVICE",
		"STT_PORT", "STT_BIND", "STT_DICT", "STT_PROMPT", "STT_LOCK", "STT_THREADS"} {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ModelsDir != "/data/models" || c.Device != "GPU" || c.Port != "8788" || c.Bind != "127.0.0.1" {
		t.Fatalf("默认值不对: %+v", c)
	}
	if c.Dict != filepath.Join("/data/dict", "stt-dict.json") {
		t.Fatalf("Dict = %q", c.Dict)
	}
	if c.DictDir != "/data/dict" || c.DictCache != 64 {
		t.Fatalf("词典配置不对: dir=%q cache=%d", c.DictDir, c.DictCache)
	}
	if c.LockPath != "/tmp/stt-gpu-server.lock" {
		t.Fatalf("LockPath = %q", c.LockPath)
	}
	if c.SilkRate != 24000 || c.MaxDuration.Seconds() != 300 {
		t.Fatalf("音频默认值不对: rate=%d max=%s", c.SilkRate, c.MaxDuration)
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
	dir := t.TempDir()
	model := filepath.Join(dir, "ggml-tiny.bin")
	if err := os.WriteFile(model, []byte("ggml"), 0o644); err != nil {
		t.Fatal(err)
	}

	// STT_MODEL_DIR 优先
	c := &Config{ModelsDir: t.TempDir(), Model: "nope.bin", ModelDir: model}
	got, err := c.ResolveModelPath()
	if err != nil || got != model {
		t.Fatalf("got %q err %v", got, err)
	}

	// 退化到 ModelsDir/Model
	c = &Config{ModelsDir: dir, Model: "ggml-tiny.bin"}
	if got, err = c.ResolveModelPath(); err != nil || got != model {
		t.Fatalf("got %q err %v", got, err)
	}

	// 目录形式：唯一模型文件
	c = &Config{ModelDir: dir}
	if got, err = c.ResolveModelPath(); err != nil || got != model {
		t.Fatalf("目录形式 got %q err %v", got, err)
	}

	// 不存在
	c = &Config{ModelsDir: dir, Model: "missing.bin"}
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
