package model

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeModel 构造一个 magic 合法、大小可控的假模型。
func fakeModel(size int) []byte {
	b := make([]byte, size)
	copy(b, "ggml")
	for i := 4; i < size; i++ {
		b[i] = byte(i % 251)
	}
	return b
}

func TestValidate(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"ggml", write("a.bin", fakeModel(2048)), false},
		{"gguf", write("b.bin", append([]byte("GGUF"), make([]byte, 2044)...)), false},
		{"短文件", write("c.bin", []byte("ggml")), true},
		{"非模型", write("d.bin", append([]byte("<htm"), make([]byte, 4096)...)), true},
		{"目录", dir, true},
		{"不存在", filepath.Join(dir, "nope.bin"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.path, "", 1024)
			if c.wantErr != (err != nil) {
				t.Fatalf("err=%v wantErr=%v", err, c.wantErr)
			}
		})
	}
}

func TestEnsureExistingSkipsDownload(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")
	if err := os.WriteFile(target, fakeModel(4096), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("已存在合法模型时不应该发起请求")
	}))
	defer srv.Close()

	res, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if res.Downloaded {
		t.Fatalf("Downloaded 应该为 false: %+v", res)
	}
	if res.Bytes != 4096 {
		t.Fatalf("Bytes = %d", res.Bytes)
	}
}

func TestEnsureDownloads(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "models", "ggml-small.bin")
	payload := fakeModel(8192)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	res, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Downloaded || res.Bytes != int64(len(payload)) {
		t.Fatalf("结果不对: %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(payload) {
		t.Fatalf("写入 %d 字节，期望 %d", len(got), len(payload))
	}
	if _, err := os.Stat(target + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part 应该已被清理")
	}
}

func TestEnsureReplacesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")
	// 半截文件：大小够但 magic 不对
	if err := os.WriteFile(target, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	payload := fakeModel(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	res, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Downloaded {
		t.Fatal("损坏的本地模型应该被重新下载")
	}
	if err := Validate(target, "", 1024); err != nil {
		t.Fatalf("下载后仍然不可用: %v", err)
	}
}

func TestEnsureHTTPError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("期望 404 错误，得到 %v", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatal("失败时不应该留下目标文件")
	}
}

func TestEnsureRejectsHTML(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")
	// 被网关换成登录页：200 + HTML
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>" + strings.Repeat("x", 4096) + "</html>"))
	}))
	defer srv.Close()

	_, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err == nil || !strings.Contains(err.Error(), "magic") {
		t.Fatalf("期望 magic 校验失败，得到 %v", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatal("失败时不应该留下目标文件")
	}
}

func TestEnsureTruncated(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")
	payload := fakeModel(4096)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 声明比实际更多，模拟连接中断
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)*2))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	_, err := Ensure(context.Background(), Spec{Path: target, URL: srv.URL, MinBytes: 1024})
	if err == nil {
		t.Fatal("截断的下载应该报错")
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatal("失败时不应该留下目标文件")
	}
	if _, statErr := os.Stat(target + ".part"); !os.IsNotExist(statErr) {
		t.Fatal("失败时不应该留下 .part")
	}
}

func TestEnsureSHA256(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ggml-small.bin")
	payload := fakeModel(4096)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	// 明显不对的摘要
	_, err := Ensure(context.Background(), Spec{
		Path:     target,
		URL:      srv.URL,
		SHA256:   strings.Repeat("0", 64),
		MinBytes: 1024,
	})
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("期望 sha256 不匹配，得到 %v", err)
	}
}

func TestEnsureWithoutURL(t *testing.T) {
	dir := t.TempDir()
	_, err := Ensure(context.Background(), Spec{Path: filepath.Join(dir, "x.bin")})
	if err == nil || !strings.Contains(err.Error(), "STT_MODEL_URL") {
		t.Fatalf("没有下载地址时应该明确提示，得到 %v", err)
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		512:            "512 B",
		2048:           "2.0 KiB",
		466 * 1 << 20:  "466.0 MiB",
		3 * 1 << 30:    "3.0 GiB",
		1024 * 1 << 20: "1.0 GiB",
	}
	for in, want := range cases {
		if got := HumanBytes(in); got != want {
			t.Fatalf("HumanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}
