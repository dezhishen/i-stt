package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dezhishen/i-stt/internal/audio"
	"github.com/dezhishen/i-stt/internal/dict"
)

// newServerWithDefaults 构造带服务端默认分组（STT_DEFAULT_GROUPS）的 Server。
func newServerWithDefaults(t *testing.T, defaults ...string) (*Server, *fakeASR) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "stt-dict.json")
	if err := os.WriteFile(path, []byte(seedDict), 0o644); err != nil {
		t.Fatal(err)
	}
	fk := &fakeASR{out: "关闭主握的空调。"}
	dec := &fakeDecoder{audio: &audio.Audio{Samples: make([]float32, 27200), SampleRate: audio.TargetRate}}
	s := New(Options{
		Dict:          dict.New(dict.Options{Dir: dir, LegacyPath: path}),
		ASR:           fk,
		Decoder:       dec,
		BasePrompt:    "基础提示词。",
		Version:       "v9.9.9",
		DefaultGroups: defaults,
	})
	return s, fk
}

func call(t *testing.T, s *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// 两段式：先拿到 raw，再按当时才知道的场景套替换。
func TestApplyDictReplacesAndTrims(t *testing.T) {
	s, _ := newServerWithDefaults(t)

	w := call(t, s, http.MethodPost, "/dict/apply",
		`{"text":"关闭主握的空调。","groups":["home"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	got := decodeBody[struct {
		Text    string      `json:"text"`
		Groups  []string    `json:"groups"`
		Matched []dict.Pair `json:"matched"`
	}](t, w)

	if got.Text != "关闭主卧的空调" {
		t.Fatalf("text = %q", got.Text)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "home" {
		t.Fatalf("groups = %v", got.Groups)
	}
	if len(got.Matched) != 1 || got.Matched[0].From != "主握" || got.Matched[0].To != "主卧" {
		t.Fatalf("matched = %+v", got.Matched)
	}
}

func TestApplyDictWithoutGroupsLeavesTextAlone(t *testing.T) {
	s, _ := newServerWithDefaults(t)

	w := call(t, s, http.MethodPost, "/dict/apply", `{"text":"关闭主握的空调。"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	got := decodeBody[struct {
		Text    string      `json:"text"`
		Groups  []string    `json:"groups"`
		Matched []dict.Pair `json:"matched"`
	}](t, w)

	if got.Text != "关闭主握的空调" { // 只去掉尾部标点
		t.Fatalf("text = %q", got.Text)
	}
	if len(got.Matched) != 0 {
		t.Fatalf("matched 应为空，得到 %+v", got.Matched)
	}
	if len(got.Groups) != 0 {
		t.Fatalf("groups = %v", got.Groups)
	}
}

func TestApplyDictUsesServerDefaults(t *testing.T) {
	s, _ := newServerWithDefaults(t, "home")

	w := call(t, s, http.MethodPost, "/dict/apply", `{"text":"关闭主握的空调。"}`)
	got := decodeBody[struct {
		Text   string   `json:"text"`
		Groups []string `json:"groups"`
	}](t, w)

	if got.Text != "关闭主卧的空调" {
		t.Fatalf("默认分组未生效，text = %q", got.Text)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "home" {
		t.Fatalf("groups = %v", got.Groups)
	}
}

func TestApplyDictRejectsEmptyText(t *testing.T) {
	s, _ := newServerWithDefaults(t)
	w := call(t, s, http.MethodPost, "/dict/apply", `{"text":"   "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
}

// transcribe 不带 groups 时应回退到服务端默认分组。
func TestTranscribeUsesServerDefaults(t *testing.T) {
	s, fk := newServerWithDefaults(t, "home")

	w := call(t, s, http.MethodPost, "/transcribe", `{"path":"/data/a.silk"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	got := decodeBody[transcribeResponse](t, w)

	if got.Text != "关闭主卧的空调" {
		t.Fatalf("默认分组未生效，text = %q", got.Text)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "home" {
		t.Fatalf("groups = %v", got.Groups)
	}
	if !strings.Contains(fk.gotPrompt, "主卧") {
		t.Fatalf("默认分组的词表未拼进提示词: %q", fk.gotPrompt)
	}
}

// 显式 groups 优先于服务端默认分组。
func TestTranscribeExplicitGroupsWinOverDefaults(t *testing.T) {
	s, _ := newServerWithDefaults(t, "home")

	w := call(t, s, http.MethodPost, "/transcribe", `{"path":"/data/a.silk","groups":["work"]}`)
	got := decodeBody[transcribeResponse](t, w)

	if got.Text != "关闭主握的空调" {
		t.Fatalf("work 组没有该替换规则，text 应为原始文本，得到 %q", got.Text)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "work" {
		t.Fatalf("groups = %v", got.Groups)
	}
}
