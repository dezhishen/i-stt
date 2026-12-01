package dict

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newEngine(t *testing.T, opts Options) (*Engine, string) {
	t.Helper()
	dir := t.TempDir()
	opts.Dir = dir
	e := New(opts)
	return e, dir
}

func mustPut(t *testing.T, e *Engine, name string, g Group) {
	t.Helper()
	if _, err := e.Put(name, g); err != nil {
		t.Fatalf("Put(%s): %v", name, err)
	}
}

// 常用词典不依赖请求分组，始终生效。
func TestCommonAlwaysApplies(t *testing.T) {
	e, dir := newEngine(t, Options{})
	if err := os.WriteFile(filepath.Join(dir, "common.json"),
		[]byte(`{"vocab":["嗯"],"replace":[{"from":"主握","to":"主卧","freq":5}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mustPut(t, e, "hermes-home", Group{Vocab: []string{"除湿"}})

	if got := e.Apply(nil, "关闭主握的空调"); got != "关闭主卧的空调" {
		t.Fatalf("common 未生效: %q", got)
	}
	if got := e.View(nil).Vocab; len(got) != 1 || got[0] != "嗯" {
		t.Fatalf("common vocab = %v", got)
	}
}

// 一组成员一个文件：写入后可被新实例从磁盘按需加载。
func TestPutWritesPerGroupFile(t *testing.T) {
	e, dir := newEngine(t, Options{})
	mustPut(t, e, "hermes-work", Group{
		Vocab:   []string{"周报", "周报", " "},
		Replace: []Pair{{From: "周抱", To: "周报", Freq: 3}},
	})

	path := filepath.Join(dir, "groups", "hermes-work.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("分组文件未生成: %v", err)
	}

	// 新实例（空缓存）也能读到
	e2 := New(Options{Dir: dir})
	g, ok := e2.Get("hermes-work")
	if !ok {
		t.Fatal("新实例加载失败")
	}
	if len(g.Vocab) != 1 || g.Vocab[0] != "周报" {
		t.Fatalf("vocab 未去重去空格: %v", g.Vocab)
	}
	if len(g.Replace) != 1 || g.Replace[0].Freq != 3 {
		t.Fatalf("replace/freq 丢失: %+v", g.Replace)
	}
}

// 容量为 1 时，加载第二个分组会把第一个淘汰。
func TestLRUEviction(t *testing.T) {
	e, _ := newEngine(t, Options{Capacity: 1})
	mustPut(t, e, "a", Group{Vocab: []string{"甲"}})
	mustPut(t, e, "b", Group{Vocab: []string{"乙"}})

	e.View([]string{"a"})
	e.View([]string{"b"})

	st := e.Stats()
	if st.Capacity != 1 || st.Loaded != 1 {
		t.Fatalf("cache = %+v", st)
	}
	if st.Evictions == 0 {
		t.Fatalf("期望发生淘汰: %+v", st)
	}
	if st.Total != 2 {
		t.Fatalf("索引里的分组数 = %d", st.Total)
	}
}

// 长 key 优先，其次词频高的先应用。
func TestApplyOrdering(t *testing.T) {
	e, _ := newEngine(t, Options{})
	mustPut(t, e, "g", Group{Replace: []Pair{
		{From: "主卧", To: "A", Freq: 1},
		{From: "主卧室", To: "B", Freq: 1},
	}})
	if got := e.Apply([]string{"g"}, "打开主卧室的灯"); got != "打开B的灯" {
		t.Fatalf("长 key 优先失败: %q", got)
	}
}

func TestTrimTrailingPunct(t *testing.T) {
	cases := map[string]string{
		"关闭空调。":     "关闭空调",
		"关闭空调！！！":   "关闭空调",
		"close it.": "close it",
		"关闭空调":      "关闭空调",
	}
	for in, want := range cases {
		if got := TrimTrailingPunct(in); got != want {
			t.Errorf("TrimTrailingPunct(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 增量修改：只动指定条目，其余保留。
func TestPatch(t *testing.T) {
	e, _ := newEngine(t, Options{})
	mustPut(t, e, "g", Group{
		Vocab:   []string{"主卧", "除湿"},
		Replace: []Pair{{From: "主握", To: "主卧"}, {From: "厨师", To: "除湿"}},
	})

	g, err := e.Patch("g", Patch{
		AddVocab:      []string{"小南瓜", "主卧"},
		RemoveVocab:   []string{"除湿"},
		AddReplace:    []Pair{{From: "小男瓜", To: "小南瓜", Freq: 9}},
		RemoveReplace: []Pair{{From: "厨师"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Vocab) != 2 || g.Vocab[0] != "主卧" || g.Vocab[1] != "小南瓜" {
		t.Fatalf("vocab = %v", g.Vocab)
	}
	if len(g.Replace) != 2 {
		t.Fatalf("replace = %+v", g.Replace)
	}
	for _, p := range g.Replace {
		if p.From == "厨师" {
			t.Fatal("按 from 删除未生效")
		}
	}
}

// 不存在的分组 PATCH 会自动创建（大模型增量治理的常见路径）。
func TestPatchCreatesGroup(t *testing.T) {
	e, _ := newEngine(t, Options{})
	g, err := e.Patch("new-app", Patch{AddVocab: []string{"词"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Vocab) != 1 {
		t.Fatalf("vocab = %v", g.Vocab)
	}
	if _, ok := e.Get("new-app"); !ok {
		t.Fatal("分组未落盘")
	}
}

func TestSearchAcrossGroups(t *testing.T) {
	e, _ := newEngine(t, Options{})
	mustPut(t, e, "home", Group{Vocab: []string{"主卧"}, Replace: []Pair{{From: "主握", To: "主卧"}}})
	mustPut(t, e, "work", Group{Vocab: []string{"主卧报表"}})

	hits, err := e.Search("主卧", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("hits = %+v", hits)
	}

	hits, _ = e.Search("主卧", []string{"work"}, 0)
	if len(hits) != 1 || hits[0].Group != "work" {
		t.Fatalf("限定分组搜索失败: %+v", hits)
	}

	if _, err := e.Search("  ", nil, 0); err == nil {
		t.Fatal("空 query 应报错")
	}
}

// 重建：报告损坏文件，清理索引里已不存在的缓存项。
func TestRebuild(t *testing.T) {
	e, dir := newEngine(t, Options{})
	mustPut(t, e, "ok", Group{Vocab: []string{"甲"}})
	e.View([]string{"ok"})

	bad := filepath.Join(dir, "groups", "broken.json")
	if err := os.WriteFile(bad, []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := e.Rebuild()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Groups != 2 {
		t.Fatalf("groups = %d", rep.Groups)
	}
	if len(rep.Invalid) != 1 || rep.Invalid[0] != "broken" {
		t.Fatalf("invalid = %v", rep.Invalid)
	}

	// 非法的那个分组不应影响正常分组
	if got := e.Apply([]string{"ok"}, "甲"); got != "甲" {
		t.Fatalf("正常分组受影响: %q", got)
	}
}

func TestImportExport(t *testing.T) {
	e, _ := newEngine(t, Options{})
	snap := Snapshot{
		Common: &Group{Replace: []Pair{{From: "主握", To: "主卧"}}},
		Groups: map[string]Group{
			"a": {Vocab: []string{"甲"}},
			"b": {Vocab: []string{"乙"}},
		},
	}
	if _, err := e.Import(snap, "replace"); err != nil {
		t.Fatal(err)
	}

	got, err := e.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Groups) != 2 || got.Common == nil {
		t.Fatalf("export = %+v", got)
	}

	// merge 模式：只覆盖给出的分组，其他保留
	if _, err := e.Import(Snapshot{Groups: map[string]Group{"c": {Vocab: []string{"丙"}}}}, "merge"); err != nil {
		t.Fatal(err)
	}
	if names := e.Names(); len(names) != 3 {
		t.Fatalf("merge 后分组 = %v", names)
	}

	// replace 模式：快照外的分组被删除
	if _, err := e.Import(Snapshot{Groups: map[string]Group{"c": {Vocab: []string{"丙"}}}}, "replace"); err != nil {
		t.Fatal(err)
	}
	if names := e.Names(); len(names) != 1 || names[0] != "c" {
		t.Fatalf("replace 后分组 = %v", names)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	e, _ := newEngine(t, Options{})
	mustPut(t, e, "a", Group{Vocab: []string{"甲"}})
	if names, err := e.Delete("a"); err != nil || len(names) != 0 {
		t.Fatalf("删除失败: %v %v", names, err)
	}
	if names, err := e.Delete("a"); err != nil || len(names) != 0 {
		t.Fatalf("重复删除应幂等: %v %v", names, err)
	}
}

// v1 的单文件词典会被切分成分组文件，旧文件改名备份。
func TestLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "stt-dict.json")
	if err := os.WriteFile(legacy, []byte(`{
		"groups": {"home": {"vocab": ["主卧"], "replace": [{"from": "主握", "to": "主卧"}]}},
		"default_groups": []
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	e := New(Options{Dir: dir, LegacyPath: legacy})
	if names := e.Names(); len(names) != 1 || names[0] != "home" {
		t.Fatalf("迁移后分组 = %v", names)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("旧文件应已改名")
	}
	if _, err := os.Stat(legacy + ".imported"); err != nil {
		t.Fatal("旧文件备份不存在")
	}
}

func TestInvalidGroupName(t *testing.T) {
	e, _ := newEngine(t, Options{})
	if _, err := e.Put("../etc", Group{}); !errors.Is(err, ErrInvalidGroupName) {
		t.Fatalf("应拒绝路径穿越: %v", err)
	}
	if _, err := e.Put("ok", Group{Replace: []Pair{{From: " "}}}); !errors.Is(err, ErrInvalidGroup) {
		t.Fatalf("应拒绝空 from: %v", err)
	}
}

// 折叠后残留的分隔符（U+FE51 这类兼容标点）必须被剥掉。
func TestTrimPunctUnicodeAware(t *testing.T) {
	cases := map[string]string{
		"你好啊\uFE51": "你好啊", // ﹑ U+FE51
		"你好啊﹑﹑":     "你好啊",
		"  ，你好啊。":   "你好啊",
		"关闭主卧的空调":   "关闭主卧的空调",
		"":          "",
	}
	for in, want := range cases {
		if got := TrimPunct(in); got != want {
			t.Fatalf("TrimPunct(%q) = %q，期望 %q", in, got, want)
		}
	}
	if got := TrimTrailingPunct("你好啊\uFE51"); got != "你好啊" {
		t.Fatalf("TrimTrailingPunct 漏了 U+FE51: %q", got)
	}
	// 数字与字母不能被当成标点剥掉
	if got := TrimPunct("  你好 123abc "); got != "你好 123abc" {
		t.Fatalf("不该剥内容: %q", got)
	}
}
