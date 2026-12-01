package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// writeConfig 写一份临时配置并返回路径。
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sttctl.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	return path
}

// isolateConfig 把默认配置路径指到临时目录，避免读到开发机上的真实配置。
func isolateConfig(t *testing.T) {
	t.Helper()
	t.Setenv("STT_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("STT_SERVER", "")
	t.Setenv("STT_TIMEOUT", "")
}

func TestConfigFileFields(t *testing.T) {
	isolateConfig(t)
	path := writeConfig(t, `{
		"server": "http://192.168.1.10:8788",
		"timeout": "90s",
		"json": true,
		"groups": ["home", "work"],
		"lang": "zh"
	}`)

	c := commonFlags{configPath: path}
	if err := c.resolve(); err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if c.server != "http://192.168.1.10:8788" {
		t.Fatalf("server = %q", c.server)
	}
	if c.timeout != 90*time.Second {
		t.Fatalf("timeout = %v", c.timeout)
	}
	if !c.jsonOut {
		t.Fatal("json 应该为 true")
	}
	if !reflect.DeepEqual(c.defaultGroups(), []string{"home", "work"}) {
		t.Fatalf("groups = %v", c.defaultGroups())
	}
	if c.defaultLang() != "zh" {
		t.Fatalf("lang = %q", c.defaultLang())
	}
	if !c.cfgFound || c.cfgPath != path {
		t.Fatalf("cfgFound=%v cfgPath=%q", c.cfgFound, c.cfgPath)
	}
}

// timeout 允许写秒数：配置文件写 90 和 "90s" 应该等价。
func TestConfigTimeoutAsSeconds(t *testing.T) {
	isolateConfig(t)
	c := commonFlags{configPath: writeConfig(t, `{"timeout": 30}`)}
	if err := c.resolve(); err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if c.timeout != 30*time.Second {
		t.Fatalf("timeout = %v", c.timeout)
	}
}

// 优先级：命令行 > 环境变量 > 配置文件 > 默认。
func TestConfigPrecedence(t *testing.T) {
	isolateConfig(t)
	path := writeConfig(t, `{"server": "http://from-file:8788", "timeout": "90s"}`)
	t.Setenv("STT_SERVER", "http://from-env:8788")

	// 命令行最高
	c := commonFlags{configPath: path, server: "http://from-flag:8788"}
	if err := c.resolve(); err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if c.server != "http://from-flag:8788" {
		t.Fatalf("命令行应优先，got %q", c.server)
	}

	// 没给命令行 → 环境变量
	c = commonFlags{configPath: path}
	if err := c.resolve(); err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if c.server != "http://from-env:8788" {
		t.Fatalf("环境变量应优先于配置文件，got %q", c.server)
	}

	// 环境变量也清掉 → 配置文件
	t.Setenv("STT_SERVER", "")
	c = commonFlags{configPath: path}
	if err := c.resolve(); err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if c.server != "http://from-file:8788" {
		t.Fatalf("应回落到配置文件，got %q", c.server)
	}
}

// 显式 -c 指向不存在的文件要报错；默认路径不存在则视为"没配"，不能报错。
func TestConfigMissingFile(t *testing.T) {
	isolateConfig(t)
	missing := filepath.Join(t.TempDir(), "nope.json")

	c := commonFlags{configPath: missing}
	if err := c.resolve(); err == nil {
		t.Fatal("-c 指向不存在的文件应该报错")
	}

	c = commonFlags{}
	if err := c.resolve(); err != nil {
		t.Fatalf("默认路径不存在不应报错: %v", err)
	}
	if c.server != defaultServer {
		t.Fatalf("应回落到默认 server，got %q", c.server)
	}
	if c.timeout != 60*time.Second {
		t.Fatalf("应回落到默认 timeout，got %v", c.timeout)
	}
}

// --config 与 -c 等价：flag 包只注册短名，长名在 run 之前改写。
func TestNormalizeConfigFlag(t *testing.T) {
	got := normalizeConfigFlag([]string{"health", "--config", "/tmp/a.json"})
	want := []string{"health", "-c", "/tmp/a.json"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	got = normalizeConfigFlag([]string{"--config=/tmp/b.json", "config"})
	want = []string{"-c=/tmp/b.json", "config"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// 不该动其它参数
	got = normalizeConfigFlag([]string{"transcribe", "--file", "-", "--group", "home"})
	want = []string{"transcribe", "--file", "-", "--group", "home"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 全局选项写在命令前面也要能用：usage 里就是这么写的。
func TestSplitGlobalFlags(t *testing.T) {
	head, rest := splitGlobalFlags([]string{"-c", "x.json", "health"})
	if !reflect.DeepEqual(head, []string{"-c", "x.json"}) || !reflect.DeepEqual(rest, []string{"health"}) {
		t.Fatalf("head=%v rest=%v", head, rest)
	}

	head, rest = splitGlobalFlags([]string{"--json", "--timeout=5s", "config", "--path"})
	if !reflect.DeepEqual(head, []string{"--json", "--timeout=5s"}) || !reflect.DeepEqual(rest, []string{"config", "--path"}) {
		t.Fatalf("head=%v rest=%v", head, rest)
	}

	// 子命令自己的参数不该被当成全局选项
	head, rest = splitGlobalFlags([]string{"transcribe", "--file", "-"})
	if len(head) != 0 || !reflect.DeepEqual(rest, []string{"transcribe", "--file", "-"}) {
		t.Fatalf("head=%v rest=%v", head, rest)
	}
}
