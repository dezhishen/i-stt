package api

import (
	"context"
	"encoding/base64"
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
	audio   *audio.Audio
	err     error
	gotPath string
	gotSize int64
}

func (f *fakeDecoder) Decode(_ context.Context, path string) (*audio.Audio, error) {
	f.gotPath = path
	if st, err := os.Stat(path); err == nil {
		f.gotSize = st.Size()
	}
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
	engine := dict.New(dict.Options{Dir: dir, LegacyPath: path})

	return &harness{
		srv: New(Options{Dict: engine, ASR: fk, Decoder: dec, BasePrompt: "基础提示词。", Version: "v9.9.9",
			Commit: "abc1234", Built: "2026-01-02T03:04:05Z", Log: nil}),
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
	if got.Commit != "abc1234" || got.Built != "2026-01-02T03:04:05Z" {
		t.Fatalf("commit/built 没有回显: %+v", got)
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

// 内联上传：客户端把字节发过来，服务端落临时文件再走同一条解码管线。
func TestTranscribeAcceptsInlineAudio(t *testing.T) {
	h := newHarness(t)
	payload := []byte("#!AMR-WB\n 假音频") // 内容不重要，解码器是假的
	body := fmt.Sprintf(`{"audio":%q,"filename":"voice.silk","groups":["home"]}`,
		base64.StdEncoding.EncodeToString(payload))

	w := h.do(t, http.MethodPost, "/transcribe", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	got := decodeBody[transcribeResponse](t, w)
	if got.Text != "关闭主卧的空调" {
		t.Fatalf("text = %q（词典应该生效）", got.Text)
	}

	if h.audio.gotPath == "/data/a.silk" || h.audio.gotPath == "" {
		t.Fatalf("应该解码临时文件，实际 %q", h.audio.gotPath)
	}
	if !strings.HasSuffix(h.audio.gotPath, ".silk") {
		t.Fatalf("临时文件应保留扩展名，实际 %q", h.audio.gotPath)
	}
	if h.audio.gotSize != int64(len(payload)) {
		t.Fatalf("临时文件大小 = %d，期望 %d", h.audio.gotSize, len(payload))
	}
	if _, err := os.Stat(h.audio.gotPath); !os.IsNotExist(err) {
		t.Fatalf("临时文件应在响后删除: %s", h.audio.gotPath)
	}
}

func TestTranscribeRejectsPathAndAudioTogether(t *testing.T) {
	h := newHarness(t)
	w := h.do(t, http.MethodPost, "/transcribe", `{"path":"/data/a.silk","audio":"AAAA"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
	if body := decodeBody[map[string]string](t, w); !strings.Contains(body["error"], "二选一") {
		t.Fatalf("error = %q", body["error"])
	}
}

func TestTranscribeRejectsOversizeAudio(t *testing.T) {
	h := newHarness(t)
	h.srv.maxUpload = 8
	body := fmt.Sprintf(`{"audio":%q}`, base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
	w := h.do(t, http.MethodPost, "/transcribe", body)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if h.audio.gotPath != "" {
		t.Fatalf("超限时不应该进入解码，实际 %q", h.audio.gotPath)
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

	// 摘要：分组名 + 常用词典规模 + 缓存状态，不逐个加载分组
	w := h.do(t, http.MethodGet, "/dict", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	sum := decodeBody[struct {
		Names  []string        `json:"names"`
		Common dict.GroupStat  `json:"common"`
		Cache  dict.CacheStats `json:"cache"`
		Hint   string          `json:"hint"`
	}](t, w)
	if len(sum.Names) != 2 {
		t.Fatalf("names = %v", sum.Names)
	}
	if sum.Cache.Capacity == 0 {
		t.Fatalf("cache = %+v", sum.Cache)
	}
	if sum.Hint == "" {
		t.Fatal("hint 不应为空")
	}

	// ?stats=1 才附带每个分组的规则数
	w = h.do(t, http.MethodGet, "/dict?stats=1", "")
	stats := decodeBody[struct {
		Available map[string]dict.GroupStat `json:"available"`
	}](t, w)
	if stats.Available["home"].Vocab != 3 || stats.Available["home"].Replace != 1 {
		t.Fatalf("available = %+v", stats.Available)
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

// 治理接口：增量改、搜、重建、导出导入。
func TestDictGovernanceEndpoints(t *testing.T) {
	h := newHarness(t)

	// PATCH：只加一条规则，其他内容保留
	w := h.do(t, http.MethodPatch, "/dict/home", `{"add_replace":[{"from":"小男瓜","to":"小南瓜","freq":7}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body = %s", w.Code, w.Body.String())
	}
	patched := decodeBody[struct {
		Vocab   int `json:"vocab"`
		Replace int `json:"replace"`
	}](t, w)
	if patched.Replace != 2 || patched.Vocab != 3 {
		t.Fatalf("patch 结果 = %+v", patched)
	}

	// 搜索
	w = h.do(t, http.MethodGet, "/dict/search?q=主握", "")
	if w.Code != http.StatusOK {
		t.Fatalf("search status = %d", w.Code)
	}
	found := decodeBody[struct {
		Hits []dict.SearchHit `json:"hits"`
	}](t, w)
	if len(found.Hits) == 0 || found.Hits[0].Group != "home" {
		t.Fatalf("hits = %+v", found.Hits)
	}

	// 重建索引
	w = h.do(t, http.MethodPost, "/dict/rebuild", "")
	if w.Code != http.StatusOK {
		t.Fatalf("rebuild status = %d", w.Code)
	}
	rep := decodeBody[dict.RebuildReport](t, w)
	if rep.Groups != 2 || len(rep.Invalid) != 0 {
		t.Fatalf("rebuild = %+v", rep)
	}

	// 导出后再导入（merge）应保持幂等
	w = h.do(t, http.MethodGet, "/dict/export", "")
	if w.Code != http.StatusOK {
		t.Fatalf("export status = %d", w.Code)
	}
	snap := decodeBody[dict.Snapshot](t, w)
	if len(snap.Groups) != 2 {
		t.Fatalf("export groups = %v", snap.Groups)
	}
	body := `{"mode":"merge","groups":{"car":{"vocab":["天窗"]}}}`
	if w = h.do(t, http.MethodPost, "/dict/import", body); w.Code != http.StatusOK {
		t.Fatalf("import status = %d, body = %s", w.Code, w.Body.String())
	}
	if names := h.dict.Names(); len(names) != 3 {
		t.Fatalf("import 后分组 = %v", names)
	}

	// 统计
	if w = h.do(t, http.MethodGet, "/dict/stats", ""); w.Code != http.StatusOK {
		t.Fatalf("stats status = %d", w.Code)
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
