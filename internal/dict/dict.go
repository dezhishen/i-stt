// Package dict 实现词典引擎（DESIGN.md §5）。
//
// 存储：一组成员一个文件（<dir>/groups/<name>.json），常用词单独放 <dir>/common.json。
// 运行：按需加载 + LRU 淘汰，分组数量增长时内存不会线性膨胀；写入只重写受影响的分组。
package dict

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	maxGroupNameLen = 64
	maxVocabWords   = 500
	maxReplacePairs = 2000
	maxWordRunes    = 64
	maxFreq         = 1_000_000
	defaultLimit    = 50
)

// 对外暴露的错误，供 HTTP 层映射状态码。
var (
	ErrInvalidGroupName = errors.New("invalid group name")
	ErrInvalidGroup     = errors.New("invalid group body")
	ErrGroupNotFound    = errors.New("group not found")
)

var groupNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Pair 是一条确定性替换规则。Freq 是词频先验，越大越先被采用。
type Pair struct {
	From string `json:"from"`
	To   string `json:"to"`
	Freq int    `json:"freq,omitempty"`
}

// Group 是一个词典分组（一个应用 / 一个使用者的词表）。
type Group struct {
	Vocab   []string `json:"vocab"`
	Replace []Pair   `json:"replace"`
}

// GroupStat 是单个分组的规模摘要。
type GroupStat struct {
	Replace int `json:"replace"`
	Vocab   int `json:"vocab"`
}

// View 是"常用词典 + 请求分组"合并后的生效视图。
type View struct {
	Groups  []string
	Replace []Pair
	Vocab   []string
}

// CacheStats 是内存占用与命中情况，用于治理观测。
type CacheStats struct {
	Capacity  int   `json:"capacity"`
	Loaded    int   `json:"loaded"`
	Total     int   `json:"total"`
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
	Evictions int64 `json:"evictions"`
}

// RebuildReport 是索引重建的结果。
type RebuildReport struct {
	Groups  int      `json:"groups"`
	Invalid []string `json:"invalid"`
	Pruned  []string `json:"pruned"`
	TookMS  int64    `json:"took_ms"`
}

// Patch 是对单个分组的增量修改（大模型友好：不必先读全量再整组覆盖）。
type Patch struct {
	AddVocab      []string `json:"add_vocab"`
	RemoveVocab   []string `json:"remove_vocab"`
	AddReplace    []Pair   `json:"add_replace"`
	RemoveReplace []Pair   `json:"remove_replace"`
}

// SearchHit 是一条搜索命中。
type SearchHit struct {
	Group string `json:"group"`
	Type  string `json:"type"` // vocab | replace
	Word  string `json:"word,omitempty"`
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Freq  int    `json:"freq,omitempty"`
}

// Snapshot 是整份词典（导出 / 导入用）。
type Snapshot struct {
	Common *Group           `json:"common,omitempty"`
	Groups map[string]Group `json:"groups"`
}

// Options 是引擎的构造参数。
type Options struct {
	Dir        string // 词典根目录（默认 /dict）
	LegacyPath string // v1 单文件词典，存在则一次性迁移
	Capacity   int    // LRU 容量（分组数），<=0 时取默认
	Log        *slog.Logger
}

type stamp struct {
	exists  bool
	size    int64
	modTime time.Time
}

// Engine 是并发安全的词典引擎。
type Engine struct {
	dir    string
	legacy string
	log    *slog.Logger

	mu          sync.RWMutex
	idx         map[string]string // name -> file path
	idxStamp    stamp
	common      *Group
	commonStamp stamp
	cache       *lru

	hits      int64
	misses    int64
	evictions int64
}

// New 创建引擎：确保目录存在、迁移旧格式、建立初版索引。
func New(opts Options) *Engine {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dir := opts.Dir
	if dir == "" {
		dir = "/dict"
	}
	capacity := opts.Capacity
	if capacity <= 0 {
		capacity = 64
	}
	e := &Engine{
		dir:    dir,
		legacy: opts.LegacyPath,
		log:    log.With("component", "dict", "dir", dir),
		idx:    map[string]string{},
		cache:  newLRU(capacity),
	}
	if err := os.MkdirAll(e.groupsDir(), 0o755); err != nil {
		e.log.Error("无法创建词典目录，将只读运行", "err", err)
	}
	e.importLegacy()

	e.mu.Lock()
	e.refreshIndexLocked(true)
	e.mu.Unlock()

	e.loadCommon()
	e.log.Info("词典就绪",
		"groups", len(e.indexSnapshot()), "common_vocab", len(e.Common().Vocab),
		"common_replace", len(e.Common().Replace), "cache_capacity", capacity)
	return e
}

// Dir 返回词典根目录。
func (e *Engine) Dir() string { return e.dir }

// ---------------------------------------------------------------- 查询

// Names 返回所有分组名（按字典序）。
func (e *Engine) Names() []string {
	e.mu.RLock()
	idx := e.indexSnapshotLocked()
	e.mu.RUnlock()
	names := make([]string, 0, len(idx))
	for name := range idx {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Common 返回常用词典（跨应用，始终生效）。
func (e *Engine) Common() Group {
	if g := e.loadCommon(); g != nil {
		return cloneGroup(*g)
	}
	return Group{Vocab: []string{}, Replace: []Pair{}}
}

// Stats 返回缓存与索引的运行状态。
func (e *Engine) Stats() CacheStats {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return CacheStats{
		Capacity:  e.cache.capacity,
		Loaded:    e.cache.len(),
		Total:     len(e.idx),
		Hits:      e.hits,
		Misses:    e.misses,
		Evictions: e.evictions,
	}
}

// Summary 返回每个分组的规则数（O(分组数)，会逐个加载，仅供治理面板使用）。
func (e *Engine) Summary() (map[string]GroupStat, []string) {
	names := e.Names()
	out := make(map[string]GroupStat, len(names))
	for _, name := range names {
		g, err := e.loadGroup(name)
		if err != nil {
			continue
		}
		out[name] = GroupStat{Replace: len(g.Replace), Vocab: len(g.Vocab)}
	}
	return out, names
}

// View 返回"常用词典 + 请求分组"合并后的生效内容；不存在的分组名被忽略。
func (e *Engine) View(groups []string) View {
	sources := make([]Group, 0, len(groups)+1)
	if c := e.loadCommon(); c != nil {
		sources = append(sources, *c)
	}

	v := View{Groups: []string{}, Replace: []Pair{}, Vocab: []string{}}
	seen := make(map[string]bool, len(groups))
	for _, name := range groups {
		if seen[name] {
			continue
		}
		g, err := e.loadGroup(name)
		if err != nil {
			continue
		}
		seen[name] = true
		v.Groups = append(v.Groups, name)
		sources = append(sources, *g)
	}

	vocabSeen := make(map[string]bool)
	ruleSeen := make(map[string]bool)
	for _, g := range sources {
		for _, w := range g.Vocab {
			if w == "" || vocabSeen[w] {
				continue
			}
			vocabSeen[w] = true
			v.Vocab = append(v.Vocab, w)
		}
		for _, p := range g.Replace {
			key := p.From + "\x00" + p.To
			if p.From == "" || ruleSeen[key] {
				continue
			}
			ruleSeen[key] = true
			v.Replace = append(v.Replace, p)
		}
	}

	// 长 key 优先（"主卧室" 先于 "主卧"）；同长时词频高的先来，最后按字典序保证稳定。
	sort.SliceStable(v.Replace, func(i, j int) bool {
		a, b := v.Replace[i], v.Replace[j]
		if la, lb := len([]rune(a.From)), len([]rune(b.From)); la != lb {
			return la > lb
		}
		if a.Freq != b.Freq {
			return a.Freq > b.Freq
		}
		return a.From < b.From
	})
	return v
}

// Vocab 返回合并后的词表。
func (e *Engine) Vocab(groups []string) []string { return e.View(groups).Vocab }

// Apply 对文本套用替换规则并去掉尾部标点（DESIGN.md §5.4）。
func (e *Engine) Apply(groups []string, text string) string {
	out, _ := e.ApplyDetailed(groups, text)
	return out
}

// ApplyDetailed 同 Apply，并返回命中的规则（用于两段式试算）。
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
	return TrimPunct(out), matched
}

// Get 返回单个分组的副本。
func (e *Engine) Get(name string) (Group, bool) {
	g, err := e.loadGroup(name)
	if err != nil {
		return Group{Vocab: []string{}, Replace: []Pair{}}, false
	}
	return cloneGroup(*g), true
}

// ---------------------------------------------------------------- 治理：写

// Put 整体替换一个分组（幂等），返回当前分组名列表。
func (e *Engine) Put(name string, g Group) ([]string, error) {
	if err := validateGroupName(name); err != nil {
		return nil, err
	}
	norm, err := normalizeGroup(g)
	if err != nil {
		return nil, err
	}
	if err := writeGroupFile(e.groupPath(name), norm); err != nil {
		return nil, err
	}
	e.storeInCache(name, norm)
	e.log.Info("分组已写入", "group", name, "vocab", len(norm.Vocab), "replace", len(norm.Replace))
	return e.Names(), nil
}

// Patch 对分组做增量修改：只动指定的词/规则，不覆盖其他内容。
func (e *Engine) Patch(name string, p Patch) (Group, error) {
	if err := validateGroupName(name); err != nil {
		return Group{}, err
	}
	cur, err := e.loadGroup(name)
	if err != nil && !errors.Is(err, ErrGroupNotFound) {
		return Group{}, err
	}
	base := Group{Vocab: []string{}, Replace: []Pair{}}
	if cur != nil {
		base = cloneGroup(*cur)
	}

	next := applyPatch(base, p)
	norm, err := normalizeGroup(next)
	if err != nil {
		return Group{}, err
	}
	if err := writeGroupFile(e.groupPath(name), norm); err != nil {
		return Group{}, err
	}
	e.storeInCache(name, norm)
	e.log.Info("分组已增量修改", "group", name,
		"add_vocab", len(p.AddVocab), "remove_vocab", len(p.RemoveVocab),
		"add_replace", len(p.AddReplace), "remove_replace", len(p.RemoveReplace))
	return cloneGroup(norm), nil
}

// Delete 删除分组（幂等）。
func (e *Engine) Delete(name string) ([]string, error) {
	if err := validateGroupName(name); err != nil {
		return nil, err
	}
	path, ok := e.pathFor(name)
	if ok {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("dict: 删除 %s 失败: %w", path, err)
		}
	}
	e.mu.Lock()
	delete(e.idx, name)
	e.cache.remove(name)
	e.mu.Unlock()
	e.log.Info("分组已删除", "group", name)
	return e.Names(), nil
}

// Import 批量写入。mode=replace 时先删除快照里没有的分组（危险操作，需显式指定）。
func (e *Engine) Import(s Snapshot, mode string) ([]string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		return nil, fmt.Errorf("%w: mode 只支持 merge / replace", ErrInvalidGroup)
	}

	written := 0
	for name, g := range s.Groups {
		if err := validateGroupName(name); err != nil {
			return nil, err
		}
		norm, err := normalizeGroup(g)
		if err != nil {
			return nil, fmt.Errorf("group %s: %w", name, err)
		}
		if err := writeGroupFile(e.groupPath(name), norm); err != nil {
			return nil, err
		}
		e.storeInCache(name, norm)
		written++
	}

	if s.Common != nil {
		norm, err := normalizeGroup(*s.Common)
		if err != nil {
			return nil, fmt.Errorf("common: %w", err)
		}
		if err := writeGroupFile(e.commonPath(), norm); err != nil {
			return nil, err
		}
		e.mu.Lock()
		g := norm
		e.common = &g
		e.commonStamp, _ = statFile(e.commonPath())
		e.mu.Unlock()
	}

	removed := 0
	if mode == "replace" {
		for _, name := range e.Names() {
			if _, keep := s.Groups[name]; keep {
				continue
			}
			if _, err := e.Delete(name); err != nil {
				return nil, err
			}
			removed++
		}
	}
	e.log.Info("词典已导入", "written", written, "removed", removed, "mode", mode)
	return e.Names(), nil
}

// Export 导出整份词典（含常用词典）。
func (e *Engine) Export() (Snapshot, error) {
	out := Snapshot{Groups: map[string]Group{}}
	if c := e.loadCommon(); c != nil {
		g := cloneGroup(*c)
		out.Common = &g
	}
	for _, name := range e.Names() {
		g, err := e.loadGroup(name)
		if err != nil {
			return Snapshot{}, err
		}
		out.Groups[name] = cloneGroup(*g)
	}
	return out, nil
}

// Search 在分组里搜词/规则。query 为空返回错误；groups 为空表示全量（逐文件流式扫描）。
func (e *Engine) Search(query string, groups []string, limit int) ([]SearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("%w: query 不能为空", ErrInvalidGroup)
	}
	if limit <= 0 || limit > 500 {
		limit = defaultLimit
	}
	needle := strings.ToLower(q)

	targets := groups
	if len(targets) == 0 {
		targets = e.Names()
	}

	hits := make([]SearchHit, 0, 16)
	for _, name := range targets {
		path, ok := e.pathFor(name)
		if !ok {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// 先做字节级预筛，避免为不相关的分组付 JSON 解析成本。
		if !bytes.Contains(bytes.ToLower(raw), []byte(needle)) {
			continue
		}
		g, err := readGroupFile(path)
		if err != nil {
			continue
		}
		for _, w := range g.Vocab {
			if strings.Contains(strings.ToLower(w), needle) {
				hits = append(hits, SearchHit{Group: name, Type: "vocab", Word: w})
			}
		}
		for _, p := range g.Replace {
			if strings.Contains(strings.ToLower(p.From), needle) ||
				strings.Contains(strings.ToLower(p.To), needle) {
				hits = append(hits, SearchHit{Group: name, Type: "replace", From: p.From, To: p.To, Freq: p.Freq})
			}
		}
		if len(hits) >= limit {
			return hits[:limit], nil
		}
	}
	return hits, nil
}

// Rebuild 重建索引：重新扫描目录、校验每个文件、清理失效缓存项。
func (e *Engine) Rebuild() (RebuildReport, error) {
	started := time.Now()

	e.mu.Lock()
	e.refreshIndexLocked(true)
	idx := e.indexSnapshotLocked()
	e.mu.Unlock()

	rep := RebuildReport{Groups: len(idx), Invalid: []string{}, Pruned: []string{}}
	for name, path := range idx {
		if _, err := readGroupFile(path); err != nil {
			rep.Invalid = append(rep.Invalid, name)
			e.log.Warn("分组文件无效", "group", name, "err", err)
		}
	}
	sort.Strings(rep.Invalid)

	e.mu.Lock()
	for _, name := range e.cache.names() {
		if _, ok := e.idx[name]; !ok {
			e.cache.remove(name)
			rep.Pruned = append(rep.Pruned, name)
		}
	}
	e.mu.Unlock()

	rep.TookMS = time.Since(started).Milliseconds()
	e.log.Info("索引已重建", "groups", rep.Groups, "invalid", len(rep.Invalid),
		"pruned", len(rep.Pruned), "took_ms", rep.TookMS)
	return rep, nil
}

// ---------------------------------------------------------------- 内部实现

func (e *Engine) indexSnapshot() map[string]string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.indexSnapshotLocked()
}

func (e *Engine) indexSnapshotLocked() map[string]string {
	out := make(map[string]string, len(e.idx))
	for k, v := range e.idx {
		out[k] = v
	}
	return out
}

// refreshIndexLocked 在目录 stamp 变化或强制时重扫；调用方需持锁。
func (e *Engine) refreshIndexLocked(force bool) {
	st, _ := statFile(e.groupsDir())
	if !force && st == e.idxStamp {
		return
	}
	idx, err := listGroupFiles(e.groupsDir())
	if err != nil {
		e.log.Error("扫描分组目录失败", "err", err)
		return
	}
	e.idx = idx
	e.idxStamp = st
}

// pathFor 返回分组文件路径；索引里没有时强制刷新一次（文件可能是外部新增的）。
func (e *Engine) pathFor(name string) (string, bool) {
	e.mu.RLock()
	p, ok := e.idx[name]
	e.mu.RUnlock()
	if ok {
		return p, true
	}
	e.mu.Lock()
	e.refreshIndexLocked(true)
	p, ok = e.idx[name]
	e.mu.Unlock()
	return p, ok
}

// loadGroup 按需加载一个分组；命中 LRU 且文件未变则直接用缓存。
func (e *Engine) loadGroup(name string) (*Group, error) {
	path, ok := e.pathFor(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrGroupNotFound, name)
	}
	st, _ := statFile(path)

	e.mu.Lock()
	if ent := e.cache.get(name); ent != nil && st.exists && ent.stamp == st {
		e.hits++
		g := ent.group
		e.mu.Unlock()
		return &g, nil
	}
	e.misses++
	e.mu.Unlock()

	g, err := readGroupFile(path)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if evicted := e.cache.put(&cacheEntry{name: name, group: g, stamp: st}); evicted != "" {
		e.evictions++
	}
	e.mu.Unlock()
	return &g, nil
}

// loadCommon 读取常用词典（mtime 变化时重载）。
func (e *Engine) loadCommon() *Group {
	path := e.commonPath()
	st, _ := statFile(path)

	e.mu.RLock()
	if !st.exists {
		e.mu.RUnlock()
		return nil
	}
	if e.common != nil && e.commonStamp == st {
		g := *e.common
		e.mu.RUnlock()
		return &g
	}
	e.mu.RUnlock()

	g, err := readGroupFile(path)
	if err != nil {
		e.log.Error("常用词典解析失败，沿用上一版", "err", err)
		e.mu.RLock()
		defer e.mu.RUnlock()
		if e.common == nil {
			return nil
		}
		c := *e.common
		return &c
	}

	e.mu.Lock()
	e.common = &g
	e.commonStamp = st
	e.mu.Unlock()
	return &g
}

func (e *Engine) storeInCache(name string, g Group) {
	path := e.groupPath(name)
	st, _ := statFile(path)
	e.mu.Lock()
	if evicted := e.cache.put(&cacheEntry{name: name, group: g, stamp: st}); evicted != "" {
		e.evictions++
	}
	e.idx[name] = path
	e.idxStamp, _ = statFile(e.groupsDir())
	e.mu.Unlock()
}

func validateGroupName(name string) error {
	if !groupNameRe.MatchString(name) {
		return fmt.Errorf("%w: %q 只允许 [A-Za-z0-9_-] 且长度 1..%d", ErrInvalidGroupName, name, maxGroupNameLen)
	}
	return nil
}

func applyPatch(g Group, p Patch) Group {
	out := cloneGroup(g)

	if len(p.RemoveVocab) > 0 {
		drop := make(map[string]bool, len(p.RemoveVocab))
		for _, w := range p.RemoveVocab {
			drop[strings.TrimSpace(w)] = true
		}
		kept := out.Vocab[:0]
		for _, w := range out.Vocab {
			if !drop[w] {
				kept = append(kept, w)
			}
		}
		out.Vocab = kept
	}
	out.Vocab = append(out.Vocab, p.AddVocab...)

	if len(p.RemoveReplace) > 0 {
		type key struct{ from, to string }
		drop := make(map[key]bool, len(p.RemoveReplace))
		for _, r := range p.RemoveReplace {
			drop[key{strings.TrimSpace(r.From), strings.TrimSpace(r.To)}] = true
		}
		kept := out.Replace[:0]
		for _, r := range out.Replace {
			if drop[key{r.From, ""}] || drop[key{r.From, r.To}] {
				continue
			}
			kept = append(kept, r)
		}
		out.Replace = kept
	}
	out.Replace = append(out.Replace, p.AddReplace...)
	return out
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

	ruleIdx := make(map[string]int, len(g.Replace))
	for _, p := range g.Replace {
		from := strings.TrimSpace(p.From)
		to := strings.TrimSpace(p.To)
		if from == "" {
			return Group{}, fmt.Errorf("%w: replace.from 不能为空", ErrInvalidGroup)
		}
		if len([]rune(from)) > maxWordRunes || len([]rune(to)) > maxWordRunes {
			return Group{}, fmt.Errorf("%w: replace 规则超过 %d 字", ErrInvalidGroup, maxWordRunes)
		}
		freq := p.Freq
		if freq < 0 {
			freq = 0
		}
		if freq > maxFreq {
			freq = maxFreq
		}
		key := from + "\x00" + to
		if i, ok := ruleIdx[key]; ok {
			if freq > out.Replace[i].Freq { // 同一规则重复出现时保留更高词频
				out.Replace[i].Freq = freq
			}
			continue
		}
		ruleIdx[key] = len(out.Replace)
		out.Replace = append(out.Replace, Pair{From: from, To: to, Freq: freq})
	}
	return out, nil
}

// TrimTrailingPunct 去掉文本尾部的标点与空白（DESIGN.md §5.4）。
//
// 不维护标点清单：凡不是字母/数字/汉字的都算标点。之前用固定 cutset，
// 漏了 U+FE51（﹑）这类兼容标点，折叠后会把分隔符留在句尾。
func TrimTrailingPunct(s string) string {
	return strings.TrimRightFunc(s, isPunctRune)
}

// TrimPunct 去掉文本首尾的标点与空白。
func TrimPunct(s string) string {
	return strings.TrimFunc(s, isPunctRune)
}

func isPunctRune(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r)
}

func cloneGroup(g Group) Group {
	out := Group{
		Vocab:   append([]string{}, g.Vocab...),
		Replace: append([]Pair{}, g.Replace...),
	}
	return out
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
