package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dezhishen/i-stt/internal/asr"
	"github.com/dezhishen/i-stt/internal/audio"
	"github.com/dezhishen/i-stt/internal/dict"
)

// ---------------------------------------------------------------- fakes

type fakeASR struct {
	out       string
	err       error
	gotLang   string
	gotPrompt string
	calls     int
}

func (f *fakeASR) Transcribe(_ context.Context, samples []float32, opts asr.Options) (string, error) {
	f.calls++
	f.gotLang = opts.Language
	f.gotPrompt = opts.Prompt
	if f.err != nil {
		return "", f.err
	}
	return f.out, nil
}

func (f *fakeASR) Info() asr.Info {
	return asr.Info{Device: "GPU", Model: "/models/ggml-small.bin", Backend: "fake"}
}

func (f *fakeASR) Close() error { return nil }

type fakeDecoder struct {
	audio *audio.Audio
	err   error
}

func (f *fakeDecoder) Decode(_ context.Context, _ string) (*audio.Audio, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.audio, nil
}

// ---------------------------------------------------------------- helpers

const seedDict = `{
  "groups": {
    "home": {
      "vocab": ["主卧", "除湿", "小南瓜"],
      "replace": [{"from": "主握", "to": "主卧"}]
    },
    "work": {"vocab": ["周报"], "replace": []}
  },
  "default_groups": []
}`

type harness struct {
	srv   *Server
	asr   *fakeASR
	dict  *dict.Engine
	audio *fakeDecoder
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "stt-dict.json")
	if err := os.WriteFile(path, []byte(seedDict), 0o644); err != nil {
		t.Fatal(err)
	}

	fk := &fakeASR{out: "关闭主握的空调。"}
	dec := &fakeDecoder{audio: &audio.Audio{Samples: make([]float32, 27200), SampleRate: audio.TargetRate}}
	engine := dict.New(path, nil)

	return &harness{
		srv:   New(Options{Dict: engine, ASR: fk, Decoder: dec, BasePrompt: "基础提示词。", Version: "v9.9.9", Log: nil}),
		asr:   fk,
		dict:  engine,
		audio: dec,
	}
}

func (h *harness) do(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, r)
	return w
}

func decodeBody[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, w.Body.String())
	}
	return v
}

// ---------------------------------------------------------------- tests

func TestHealth(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodGet, "/health", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	got := decodeBody[healthResponse](t, w)
	if !got.OK || got.Device != "GPU" || got.Model == "" {
		t.Fatalf("意外响应: %+v", got)
	}
	if got.Version != "v9.9.9" {
		t.Fatalf("version = %q，期望回显构建版本", got.Version)
	}
}

func TestTranscribeRejectsRelativePath(t *testing.T) {
	h := newHarness(t)
	h.audio.err = fmt.Errorf("%w: relative.wav", audio.ErrInputNotFound)

	w := h.do(t, http.MethodPost, "/transcribe", `{"path":"relative.wav"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	body := decodeBody[map[string]string](t, w)
	if !strings.Contains(body["error"], "input not found") {
		t.Fatalf("error = %q", body["error"])
	}
}

func TestTranscribeEmptyPath(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPost, "/transcribe", `{}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestTranscribeWithoutGroupsLeavesTextUntouched(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPost, "/transcribe", `{"path":"/data/a.silk"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	got := decodeBody[transcribeResponse](t, w)
	if got.Text != "关闭主握的空调" { // 词典未启用，只去掉尾部标点
		t.Fatalf("text = %q", got.Text)
	}
	if got.Raw != "关闭主握的空调。" {
		t.Fatalf("raw = %q", got.Raw)
	}
	if len(got.Groups) != 0 {
		t.Fatalf("groups = %v，期望空", got.Groups)
	}
	if got.Dur != 1.7 {
		t.Fatalf("dur = %v，期望 1.7", got.Dur)
	}
	if got.Device != "GPU" {
		t.Fatalf("device = %q", got.Device)
	}
	if h.asr.gotLang != "zh" {
		t.Fatalf("默认语言 = %q，期望 zh", h.asr.gotLang)
	}
	if strings.Contains(h.asr.gotPrompt, "主卧") {
		t.Fatalf("未请求分组时不应把词表拼进提示词: %q", h.asr.gotPrompt)
	}
}

func TestTranscribeWithGroupAppliesDict(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPost, "/transcribe", `{"path":"/data/a.silk","groups":["home","nope"],"language":"en"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	got := decodeBody[transcribeResponse](t, w)
	if got.Text != "关闭主卧的空调" {
		t.Fatalf("text = %q，期望替换生效", got.Text)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "home" {
		t.Fatalf("groups = %v，无效分组应被忽略", got.Groups)
	}
	if h.asr.gotLang != "en" {
		t.Fatalf("language 未透传: %q", h.asr.gotLang)
	}
	if !strings.Contains(h.asr.gotPrompt, "主卧") {
		t.Fatalf("词表未拼进提示词: %q", h.asr.gotPrompt)
	}
}

func TestTranscribeBackendFailureIs500(t *testing.T) {
	h := newHarness(t)
	h.asr.err = asr.ErrTranscribe

	w := h.do(t, http.MethodPost, "/transcribe", `{"path":"/data/a.silk"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", w.Code)
	}
	body := decodeBody[map[string]string](t, w)
	if !strings.Contains(body["error"], "Transcribe") {
		t.Fatalf("error = %q", body["error"])
	}
}

func TestGetDictSummaryAndView(t *testing.T) {
	h := newHarness(t)

	w := h.do(t, http.MethodGet, "/dict", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	sum := decodeBody[struct {
		Available map[string]dict.GroupStat `json:"available"`
		Hint      string                    `json:"hint"`
	}](t, w)
	if sum.Available["home"].Vocab != 3 || sum.Available["home"].Replace != 1 {
		t.Fatalf("available = %+v", sum.Available)
	}
	if sum.Hint == "" {
		t.Fatal("hint 不应为空")
	}

	w = h.do(t, http.MethodGet, "/dict?groups=home", "")
	view := decodeBody[struct {
		Groups      []string    `json:"groups"`
		Replace     []dict.Pair `json:"replace"`
		Vocab       []string    `json:"vocab"`
		PromptChars int         `json:"prompt_chars"`
	}](t, w)
	if len(view.Replace) != 1 || view.Replace[0].To != "主卧" {
		t.Fatalf("replace = %+v", view.Replace)
	}
	if len(view.Vocab) != 3 {
		t.Fatalf("vocab = %v", view.Vocab)
	}
	if view.PromptChars <= 0 {
		t.Fatalf("prompt_chars = %d", view.PromptChars)
	}
}

func TestPutAndDeleteDict(t *testing.T) {
	h := newHarness(t)

	w := h.do(t, http.MethodPut, "/dict/car", `{"vocab":["天窗"],"replace":[{"from":"天川","to":"天窗"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	put := decodeBody[struct {
		OK     bool     `json:"ok"`
		Group  string   `json:"group"`
		Groups []string `json:"groups"`
	}](t, w)
	if !put.OK || put.Group != "car" || len(put.Groups) != 3 {
		t.Fatalf("put = %+v", put)
	}

	w = h.do(t, http.MethodDelete, "/dict/car", "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d", w.Code)
	}
	del := decodeBody[struct {
		Groups []string `json:"groups"`
	}](t, w)
	if len(del.Groups) != 2 {
		t.Fatalf("删除后剩余 = %v", del.Groups)
	}

	// 幂等
	if w = h.do(t, http.MethodDelete, "/dict/car", ""); w.Code != http.StatusOK {
		t.Fatalf("重复删除 status = %d", w.Code)
	}
}

func TestPutDictRejectsBadGroupName(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPut, "/dict/..%2Fetc", `{"vocab":["x"]}`)
	if w.Code == http.StatusOK {
		t.Fatalf("期望拒绝非法分组名，得到 %d", w.Code)
	}
}

func TestPutDictRejectsUnknownField(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPut, "/dict/home", `{"vocab":["x"],"typo":1}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newHarness(t)
	if w := h.do(t, http.MethodGet, "/transcribe", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d，期望 405", w.Code)
	}
}
