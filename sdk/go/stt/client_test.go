package stt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranscribeRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/transcribe" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":"关闭主卧的空调","raw":"关闭主握的空调。","device":"GPU","groups":["home"],"dur":1.7}`))
	}))
	defer srv.Close()

	c := New(srv.URL, WithTimeout(5*time.Second))
	res, err := c.Transcribe(context.Background(), TranscribeRequest{
		Path: "/data/a.silk", Groups: []string{"home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "关闭主卧的空调" || res.Raw != "关闭主握的空调。" {
		t.Fatalf("意外响应: %+v", res)
	}
	if res.Device != "GPU" || res.Dur != 1.7 {
		t.Fatalf("意外响应: %+v", res)
	}
}

func TestTranscribeNotFoundIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"input not found: a.silk（必须是容器内可见的绝对路径）"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL).Transcribe(context.Background(), TranscribeRequest{Path: "a.silk"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("期望 ErrNotFound，得到 %v", err)
	}
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest {
		t.Fatalf("期望带状态码的 *Error，得到 %#v", err)
	}
}

func TestTranscribeServerErrorIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"Transcribe: whisper_full 返回 -3"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL).Transcribe(context.Background(), TranscribeRequest{Path: "/a.wav"})
	if !errors.Is(err, ErrTranscribe) {
		t.Fatalf("期望 ErrTranscribe，得到 %v", err)
	}
}

func TestServiceDownFailsExplicitly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // 立刻不可达

	_, err := New(url, WithTimeout(500*time.Millisecond)).Health(context.Background())
	if !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("服务不可用必须显式失败并返回 ErrServiceUnavailable，得到 %v", err)
	}
}

func TestHealthAndDict(t *testing.T) {
	var putBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/health":
			w.Write([]byte(`{"ok":true,"device":"GPU","model":"/models/ggml-small.bin","version":"v1.2.3"}`))
		case r.URL.Path == "/dict" && r.URL.Query().Get("groups") == "home,work":
			w.Write([]byte(`{"groups":["home","work"],"replace":[{"from":"主握","to":"主卧"}],"vocab":["主卧"],"prompt_chars":69}`))
		case r.URL.Path == "/dict":
			w.Write([]byte(`{"available":{"home":{"replace":1,"vocab":3}},"hint":"用 ?groups=home 查看"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/dict/home":
			buf := make([]byte, r.ContentLength)
			r.Body.Read(buf)
			putBody = string(buf)
			w.Write([]byte(`{"ok":true,"group":"home","groups":["home"]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/dict/home":
			w.Write([]byte(`{"ok":true,"group":"home","groups":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(srv.URL)

	h, err := c.Health(ctx)
	if err != nil || !h.OK || h.Device != "GPU" {
		t.Fatalf("health = %+v, err = %v", h, err)
	}
	if h.Version != "v1.2.3" {
		t.Fatalf("服务端版本未解析: %+v", h)
	}

	sum, err := c.GetDict(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Available["home"].Vocab != 3 || sum.Hint == "" {
		t.Fatalf("summary = %+v", sum)
	}

	view, err := c.GetDict(ctx, []string{"home", "work"})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Groups) != 2 || view.PromptChars != 69 {
		t.Fatalf("view = %+v", view)
	}

	if err := c.PutDictGroup(ctx, "home", DictGroup{
		Vocab:   []string{"主卧"},
		Replace: []DictPair{{From: "主握", To: "主卧"}},
	}); err != nil {
		t.Fatal(err)
	}
	if putBody == "" {
		t.Fatal("PUT 请求体为空")
	}

	if err := c.DeleteDictGroup(ctx, "home"); err != nil {
		t.Fatal(err)
	}
}

func TestBaseURLTrailingSlash(t *testing.T) {
	c := New("http://127.0.0.1:8788/")
	if c.BaseURL != "http://127.0.0.1:8788" {
		t.Fatalf("BaseURL = %q", c.BaseURL)
	}
}

func TestApplyDict(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/dict/apply" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":"关闭主卧的空调","groups":["home"],"matched":[{"from":"主握","to":"主卧"}]}`))
	}))
	defer srv.Close()

	res, err := New(srv.URL).ApplyDict(context.Background(), ApplyRequest{
		Text:   "关闭主握的空调。",
		Groups: []string{"home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "关闭主卧的空调" {
		t.Fatalf("text = %q", res.Text)
	}
	if len(res.Matched) != 1 || res.Matched[0].To != "主卧" {
		t.Fatalf("matched = %+v", res.Matched)
	}
	if !strings.Contains(gotBody, `"text":"关闭主握的空调。"`) || !strings.Contains(gotBody, `"groups":["home"]`) {
		t.Fatalf("请求体不对: %s", gotBody)
	}
}

// 内联上传：Audio 必须按 base64 发出去，且能被服务端原样解回来。
func TestTranscribeInlineAudioRoundTrip(t *testing.T) {
	payload := []byte{0x02, 0x23, 0x21, 0x53, 0x49, 0x4C, 0x4B, 0x00}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("请求体不是 JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok","raw":"ok","device":"GPU","groups":[],"dur":0.5}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL).Transcribe(context.Background(), TranscribeRequest{
		Audio: payload, Filename: "a.silk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["path"] != nil {
		t.Fatalf("上传模式下不应该再发 path: %v", got["path"])
	}
	if got["filename"] != "a.silk" {
		t.Fatalf("filename = %v", got["filename"])
	}
	raw, _ := got["audio"].(string)
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("audio 不是 base64: %v (%q)", err, raw)
	}
	if string(decoded) != string(payload) {
		t.Fatalf("音频字节被改动: %v", decoded)
	}
}

func TestTranscribeFileReadsLocalBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voice.silk")
	if err := os.WriteFile(path, []byte("hello-silk"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok","raw":"ok","device":"GPU","groups":[],"dur":0.5}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL).TranscribeFile(context.Background(), path,
		TranscribeRequest{Groups: []string{"home"}}); err != nil {
		t.Fatal(err)
	}
	if got["filename"] != "voice.silk" {
		t.Fatalf("filename = %v", got["filename"])
	}
	if raw, _ := got["audio"].(string); raw == "" {
		t.Fatal("audio 应该被填上")
	}
	if groups, _ := got["groups"].([]any); len(groups) != 1 {
		t.Fatalf("groups 应该透传: %v", got["groups"])
	}
}
