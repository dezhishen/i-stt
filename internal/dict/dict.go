// Package dict 实现词典引擎（DESIGN.md §5）。
//
// 关键语义：
//   - 分组只在请求显式指定时生效，空/缺省 = 不启用任何词典
//   - vocab 拼进 initial_prompt，replace 对转写结果做确定性字符串替换
//   - 文件 mtime/size 变化即热加载；解析失败沿用上一版，绝不让服务不可用
//   - 写入必须原子（临时文件 + rename）
package dict

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxGroupNameLen = 64
	maxVocabWords   = 200
	maxReplacePairs = 500
	maxWordRunes    = 64
)

// ErrInvalidGroupName 表示分组名不合法（只允许 [A-Za-z0-9_-]）。
var ErrInvalidGroupName = errors.New("invalid group name")

// ErrInvalidGroup 表示分组内容不合法。
var ErrInvalidGroup = errors.New("invalid group body")

var groupNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Pair 是一条确定性替换规则。
type Pair struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Group 是一个词典分组。
type Group struct {
	Vocab   []string `json:"vocab"`
	Replace []Pair   `json:"replace"`
}

// fileDoc 是词典文件的磁盘结构（DESIGN.md §5.1）。
type fileDoc struct {
	Groups        map[string]Group `json:"groups"`
	DefaultGroups []string         `json:"default_groups"`
}

// GroupStat 是 GET /dict 的分组摘要。
type GroupStat struct {
	Replace int `json:"replace"`
	Vocab   int `json:"vocab"`
}

// View 是一组生效词典的合并视图。
type View struct {
	Groups  []string
	Replace []Pair
	Vocab   []string
}

type stamp struct {
	exists  bool
	size    int64
	modTime time.Time
}

// Engine 是并发安全的词典引擎。
type Engine struct {
	path string
	log  *slog.Logger

	mu       sync.RWMutex
	groups   map[string]Group
	defaults []string
	stamp    stamp
}

// New 创建引擎并尽力加载一次词典文件。
// 文件缺失或损坏都不会导致构造失败（只是没有词典），以保证服务可用性。
func New(path string, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Engine{
		path:   path,
		log:    log.With("component", "dict", "path", path),
		groups: map[string]Group{},
	}
	e.load()
	return e
}

// Path 返回词典文件路径。
func (e *Engine) Path() string { return e.path }

// Names 返回当前所有分组名（已排序）。
func (e *Engine) Names() []string {
	e.maybeReload()
	e.mu.RLock()
	defer e.mu.RUnlock()
	return sortedNames(e.groups)
}

// Summary 返回所有分组的摘要统计。
func (e *Engine) Summary() (map[string]GroupStat, []string) {
	e.maybeReload()
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string]GroupStat, len(e.groups))
	for name, g := range e.groups {
		out[name] = GroupStat{Replace: len(g.Replace), Vocab: len(g.Vocab)}
	}
	return out, sortedNames(e.groups)
}

// View 返回请求分组合并后的生效内容；不存在的分组名被忽略。
func (e *Engine) View(groups []string) View {
	e.maybeReload()
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.viewLocked(groups)
}

// Vocab 返回请求分组合并后的词表（已去重，保持请求顺序）。
func (e *Engine) Vocab(groups []string) []string {
	return e.View(groups).Vocab
}

// Apply 对转写结果应用 replace 规则，并去掉尾部标点（DESIGN.md §5.4）。
func (e *Engine) Apply(groups []string, text string) string {
	out, _ := e.ApplyDetailed(groups, text)
	return out
}

// ApplyDetailed 同 Apply，并额外返回“实际命中”的替换规则（按应用顺序）。
//
// 用于 POST /dict/apply：调用方拿到模型原始输出后，可以再按当时才知道的场景
// 套一次替换，而不必重新跑模型。
func (e *Engine) ApplyDetailed(groups []string, text string) (string, []Pair) {
	v := e.View(groups)
	out := text
	var matched []Pair
	for _, p := range v.Replace {
		if !strings.Contains(out, p.From) {
			continue
		}
		matched = append(matched, p)
		out = strings.ReplaceAll(out, p.From, p.To)
	}
	return TrimTrailingPunct(out), matched
}

// Get 返回单个分组的副本。
func (e *Engine) Get(name string) (Group, bool) {
	e.maybeReload()
	e.mu.RLock()
	defer e.mu.RUnlock()
	g, ok := e.groups[name]
	return cloneGroup(g), ok
}

// Put 整体替换一个分组（幂等）并落盘，返回剩余分组名。
func (e *Engine) Put(name string, g Group) ([]string, error) {
	if !groupNameRe.MatchString(name) {
		return nil, fmt.Errorf("%w: %q 只允许 [A-Za-z0-9_-] 且长度 1..%d", ErrInvalidGroupName, name, maxGroupNameLen)
	}
	norm, err := normalizeGroup(g)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	next := make(map[string]Group, len(e.groups)+1)
	for k, v := range e.groups {
		next[k] = v
	}
	next[name] = norm
	if err := e.writeLocked(next); err != nil {
		return nil, err
	}
	return sortedNames(e.groups), nil
}

// Delete 删除一个分组；分组不存在时同样返回成功（幂等）。
func (e *Engine) Delete(name string) ([]string, error) {
	if !groupNameRe.MatchString(name) {
		return nil, fmt.Errorf("%w: %q 只允许 [A-Za-z0-9_-] 且长度 1..%d", ErrInvalidGroupName, name, maxGroupNameLen)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if _, ok := e.groups[name]; !ok {
		return sortedNames(e.groups), nil
	}
	next := make(map[string]Group, len(e.groups))
	for k, v := range e.groups {
		if k == name {
			continue
		}
		next[k] = v
	}
	if err := e.writeLocked(next); err != nil {
		return nil, err
	}
	return sortedNames(e.groups), nil
}

// ---------------------------------------------------------------- 内部实现

// viewLocked 要求调用方已持有读锁或写锁。
func (e *Engine) viewLocked(groups []string) View {
	seen := make(map[string]bool, len(groups))
	v := View{Groups: []string{}, Replace: []Pair{}, Vocab: []string{}}

	vocabSeen := map[string]bool{}
	pairSeen := map[Pair]bool{}

	for _, name := range groups {
		if seen[name] {
			continue
		}
		g, ok := e.groups[name]
		if !ok {
			continue // 无效分组名被忽略（DESIGN.md §4.3）
		}
		seen[name] = true
		v.Groups = append(v.Groups, name)

		for _, w := range g.Vocab {
			if w == "" || vocabSeen[w] {
				continue
			}
			vocabSeen[w] = true
			v.Vocab = append(v.Vocab, w)
		}
		for _, p := range g.Replace {
			if p.From == "" || pairSeen[p] {
				continue
			}
			pairSeen[p] = true
			v.Replace = append(v.Replace, p)
		}
	}

	// 长 key 优先，避免 "主卧" 抢先匹配 "主卧室"。
	sort.SliceStable(v.Replace, func(i, j int) bool {
		return len([]rune(v.Replace[i].From)) > len([]rune(v.Replace[j].From))
	})
	return v
}

func (e *Engine) writeLocked(next map[string]Group) error {
	doc := fileDoc{Groups: next, DefaultGroups: e.defaults}
	if doc.Groups == nil {
		doc.Groups = map[string]Group{}
	}
	if doc.DefaultGroups == nil {
		doc.DefaultGroups = []string{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("dict: 序列化词典失败: %w", err)
	}
	data = append(data, '\n')
	if err := writeAtomic(e.path, data); err != nil {
		return err
	}
	e.groups = next
	e.stamp, _ = statFile(e.path)
	e.log.Info("词典已写入", "groups", len(next))
	return nil
}

func (e *Engine) load() {
	st, _ := statFile(e.path)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stamp = st
	if !st.exists {
		e.log.Warn("词典文件不存在，以空词典启动（可用 PUT /dict/{group} 创建）")
		return
	}
	doc, err := readDoc(e.path)
	if err != nil {
		// 损坏的词典不影响服务（验收 A6）。
		e.log.Error("词典文件解析失败，沿用上一版（当前为空）", "err", err)
		return
	}
	e.apply(doc)
	e.log.Info("词典已加载", "groups", len(e.groups))
}

func (e *Engine) maybeReload() {
	st, _ := statFile(e.path)
	e.mu.RLock()
	same := e.stamp == st
	e.mu.RUnlock()
	if same {
		return
	}

	// 重新读取。解析失败时只更新 stamp，避免每次请求都重复报错。
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stamp = st
	if !st.exists {
		if len(e.groups) > 0 {
			e.groups = map[string]Group{}
			e.log.Warn("词典文件被删除，词典已清空")
		}
		return
	}
	doc, err := readDoc(e.path)
	if err != nil {
		e.log.Error("词典文件解析失败，沿用上一版", "err", err)
		return
	}
	e.apply(doc)
	e.log.Info("词典已热加载", "groups", len(e.groups))
}

func (e *Engine) apply(doc *fileDoc) {
	groups := make(map[string]Group, len(doc.Groups))
	for name, g := range doc.Groups {
		if !groupNameRe.MatchString(name) {
			e.log.Warn("跳过非法分组名", "group", name)
			continue
		}
		norm, err := normalizeGroup(g)
		if err != nil {
			e.log.Warn("跳过非法的分组内容", "group", name, "err", err)
			continue
		}
		groups[name] = norm
	}
	e.groups = groups
	e.defaults = append([]string(nil), doc.DefaultGroups...)
}

func normalizeGroup(g Group) (Group, error) {
	if len(g.Vocab) > maxVocabWords {
		return Group{}, fmt.Errorf("%w: vocab 最多 %d 词，收到 %d", ErrInvalidGroup, maxVocabWords, len(g.Vocab))
	}
	if len(g.Replace) > maxReplacePairs {
		return Group{}, fmt.Errorf("%w: replace 最多 %d 条，收到 %d", ErrInvalidGroup, maxReplacePairs, len(g.Replace))
	}

	out := Group{Vocab: []string{}, Replace: []Pair{}}
	seen := make(map[string]bool, len(g.Vocab))
	for _, w := range g.Vocab {
		w = strings.TrimSpace(w)
		if w == "" || seen[w] {
			continue
		}
		if len([]rune(w)) > maxWordRunes {
			return Group{}, fmt.Errorf("%w: 词 %q 超过 %d 字", ErrInvalidGroup, w, maxWordRunes)
		}
		seen[w] = true
		out.Vocab = append(out.Vocab, w)
	}
	for _, p := range g.Replace {
		from := strings.TrimSpace(p.From)
		to := strings.TrimSpace(p.To)
		if from == "" {
			return Group{}, fmt.Errorf("%w: replace.from 不能为空", ErrInvalidGroup)
		}
		if len([]rune(from)) > maxWordRunes || len([]rune(to)) > maxWordRunes {
			return Group{}, fmt.Errorf("%w: replace 规则超过 %d 字", ErrInvalidGroup, maxWordRunes)
		}
		out.Replace = append(out.Replace, Pair{From: from, To: to})
	}
	return out, nil
}

// TrimTrailingPunct 去掉文本尾部的标点与空白（DESIGN.md §5.4）。
func TrimTrailingPunct(s string) string {
	const cut = " \t\r\n\u3000。，、！？；：,.!?;:…·~～\"'”’)）】」》〉"
	return strings.TrimRight(s, cut)
}

func cloneGroup(g Group) Group {
	out := Group{
		Vocab:   append([]string(nil), g.Vocab...),
		Replace: append([]Pair(nil), g.Replace...),
	}
	if out.Vocab == nil {
		out.Vocab = []string{}
	}
	if out.Replace == nil {
		out.Replace = []Pair{}
	}
	return out
}

func sortedNames(groups map[string]Group) []string {
	names := make([]string, 0, len(groups))
	for k := range groups {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func statFile(path string) (stamp, error) {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return stamp{}, nil
		}
		return stamp{}, err
	}
	return stamp{exists: true, size: st.Size(), modTime: st.ModTime()}, nil
}

func readDoc(path string) (*fileDoc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc fileDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("dict: 解析 %s 失败: %w", filepath.Base(path), err)
	}
	if doc.Groups == nil {
		doc.Groups = map[string]Group{}
	}
	return &doc, nil
}

// writeAtomic 以"临时文件 + fsync + rename"的方式原子替换目标文件。
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".stt-dict-*.tmp")
	if err != nil {
		return fmt.Errorf("dict: 无法在 %s 创建临时文件: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("dict: 写入临时文件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("dict: fsync 失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("dict: 关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("dict: rename 到 %s 失败: %w", path, err)
	}
	tmp = ""

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
