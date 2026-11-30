package dict

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newEngine(t *testing.T, seed string) (*Engine, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "stt-dict.json")
	if seed != "" {
		if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return New(path, nil), path
}

const seedDoc = `{
  "groups": {
    "home": {
      "vocab": ["主卧", "除湿", "小南瓜"],
      "replace": [{"from": "主握", "to": "主卧"}, {"from": "厨师", "to": "除湿"}]
    },
    "work": {
      "vocab": ["周报", "需求评审"],
      "replace": []
    }
  },
  "default_groups": []
}`

func TestMissingFileIsEmpty(t *testing.T) {
	e, _ := newEngine(t, "")
	if got := e.Names(); len(got) != 0 {
		t.Fatalf("期望空词典，得到 %v", got)
	}
	if got := e.Apply([]string{"home"}, "关闭主握的空调"); got != "关闭主握的空调" {
		t.Fatalf("空词典不应改动文本，得到 %q", got)
	}
}

func TestApplyLongestKeyFirst(t *testing.T) {
	e, _ := newEngine(t, `{"groups":{"g":{"replace":[
		{"from":"主卧","to":"A"},
		{"from":"主卧室","to":"B"}
	]}}}`)
	// "主卧室" 必须先于 "主卧" 匹配。
	if got := e.Apply([]string{"g"}, "打开主卧室的灯"); got != "打开B的灯" {
		t.Fatalf("长 key 优先失败: %q", got)
	}
}

func TestApplyRequiresExplicitGroups(t *testing.T) {
	e, _ := newEngine(t, seedDoc)
	const raw = "关闭主握的空调。"

	if got := e.Apply(nil, raw); got != "关闭主握的空调" {
		t.Fatalf("不带 groups 时词典不应生效，得到 %q", got)
	}
	if got := e.Apply([]string{"home"}, raw); got != "关闭主卧的空调" {
		t.Fatalf("带 home 分组时期望替换，得到 %q", got)
	}
	// work 分组没有该规则，不应替换
	if got := e.Apply([]string{"work"}, raw); got != "关闭主握的空调" {
		t.Fatalf("work 分组不应替换，得到 %q", got)
	}
}

func TestViewIgnoresUnknownGroups(t *testing.T) {
	e, _ := newEngine(t, seedDoc)
	v := e.View([]string{"home", "nope", "work", "home"})
	if len(v.Groups) != 2 || v.Groups[0] != "home" || v.Groups[1] != "work" {
		t.Fatalf("期望 [home work]，得到 %v", v.Groups)
	}
	if len(v.Vocab) != 5 {
		t.Fatalf("期望 vocab 合并为 5 词，得到 %v", v.Vocab)
	}
}

func TestTrimTrailingPunct(t *testing.T) {
	cases := map[string]string{
		"关闭空调。":     "关闭空调",
		"关闭空调！！！":   "关闭空调",
		"关闭空调 ...":  "关闭空调",
		"关闭空调":      "关闭空调",
		"close it.": "close it",
	}
	for in, want := range cases {
		if got := TrimTrailingPunct(in); got != want {
			t.Errorf("TrimTrailingPunct(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestPutIsPersistedAndAtomic(t *testing.T) {
	e, path := newEngine(t, seedDoc)
	names, err := e.Put("car", Group{
		Vocab:   []string{" 天窗 ", "天窗", ""},
		Replace: []Pair{{From: "天窗", To: "全景天窗"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 3 {
		t.Fatalf("期望 3 个分组，得到 %v", names)
	}

	var doc fileDoc
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("写入的文件不是合法 JSON: %v", err)
	}
	if got := doc.Groups["car"].Vocab; len(got) != 1 || got[0] != "天窗" {
		t.Fatalf("vocab 未去重/去空格: %v", got)
	}
	// 其他分组必须保留
	if _, ok := doc.Groups["home"]; !ok {
		t.Fatal("home 分组被覆盖掉了")
	}
	// 目录里不应残留临时文件
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, en := range entries {
		if filepath.Ext(en.Name()) == ".tmp" {
			t.Fatalf("残留临时文件: %s", en.Name())
		}
	}
}

func TestPutRejectsBadInput(t *testing.T) {
	e, _ := newEngine(t, seedDoc)
	if _, err := e.Put("../etc", Group{}); err == nil {
		t.Fatal("期望拒绝路径穿越的分组名")
	}
	if _, err := e.Put("ok", Group{Replace: []Pair{{From: " ", To: "x"}}}); err == nil {
		t.Fatal("期望拒绝空的 replace.from")
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	e, _ := newEngine(t, seedDoc)
	names, err := e.Delete("home")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "work" {
		t.Fatalf("期望剩余 [work]，得到 %v", names)
	}
	names, err = e.Delete("home")
	if err != nil {
		t.Fatalf("删除不存在的分组应返回 200: %v", err)
	}
	if len(names) != 1 {
		t.Fatalf("期望剩余 1 个分组，得到 %v", names)
	}
}

func TestHotReload(t *testing.T) {
	e, path := newEngine(t, seedDoc)

	next := `{"groups":{"home":{"vocab":["主卧"],"replace":[{"from":"主握","to":"主卧室"}]}}}`
	if err := os.WriteFile(path, []byte(next), 0o644); err != nil {
		t.Fatal(err)
	}
	// 保证 mtime 变化（部分文件系统精度较粗）
	_ = os.Chtimes(path, nowAdd(2), nowAdd(2))

	if got := e.Apply([]string{"home"}, "关闭主握"); got != "关闭主卧室" {
		t.Fatalf("热加载未生效，得到 %q", got)
	}
	if names := e.Names(); len(names) != 1 || names[0] != "home" {
		t.Fatalf("热加载后期望只有 home，得到 %v", names)
	}
}

func TestCorruptFileKeepsPreviousVersion(t *testing.T) {
	e, path := newEngine(t, seedDoc)
	if err := os.WriteFile(path, []byte("{ this is not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, nowAdd(2), nowAdd(2))

	if got := e.Apply([]string{"home"}, "关闭主握"); got != "关闭主卧" {
		t.Fatalf("损坏的词典应沿用上一版，得到 %q", got)
	}
}

func TestFileDeletedClearsGroups(t *testing.T) {
	e, path := newEngine(t, seedDoc)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if names := e.Names(); len(names) != 0 {
		t.Fatalf("文件删除后期望空词典，得到 %v", names)
	}
}

func nowAdd(seconds int) time.Time {
	return time.Now().Add(time.Duration(seconds) * time.Second)
}
