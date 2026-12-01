// Package stt 是本地语音转写服务的 Go SDK（DESIGN.md §9.1）。
//
// 设计原则：
//   - 零第三方依赖（只用 net/http + encoding/json）
//   - 每个调用都接受 context，默认 60s 超时
//   - 错误类型化，可用 errors.Is 判断；服务不可用时**显式失败**，绝不静默降级（验收 A7）
package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultTimeout 是默认的单次请求超时。
const DefaultTimeout = 60 * time.Second

// 类型化错误。
var (
	// ErrNotFound 表示输入不可用（路径不存在 / 非绝对路径）。
	ErrNotFound = errors.New("stt: input not found")
	// ErrServiceUnavailable 表示服务不可达（连接失败、超时）。
	ErrServiceUnavailable = errors.New("stt: service unavailable")
	// ErrTranscribe 表示服务端处理失败（解码或推理错误）。
	ErrTranscribe = errors.New("stt: transcription failed")
	// ErrBadRequest 表示请求本身不合法。
	ErrBadRequest = errors.New("stt: bad request")
)

// Error 携带 HTTP 状态与服务端返回的错误文本。
type Error struct {
	Status  int
	Message string
	kind    error
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%v: %s", e.kind, e.Message)
	}
	return fmt.Sprintf("%v (HTTP %d): %s", e.kind, e.Status, e.Message)
}

// Unwrap 让 errors.Is/As 可以匹配到哨兵错误。
func (e *Error) Unwrap() error { return e.kind }

// ---------------------------------------------------------------- 数据类型

// TranscribeRequest 是 POST /transcribe 的请求体。
type TranscribeRequest struct {
	// Path 必须是服务端可见的绝对路径。与 Audio 二选一。
	Path string `json:"path,omitempty"`
	// Audio 是音频字节，会被 JSON 编码成 base64 一起发过去。
	// 用它是为了"完全远程"：客户端不需要能把文件放到服务端磁盘上。
	// 与 Path 二选一。
	Audio []byte `json:"audio,omitempty"`
	// Filename 只在内联上传时有意义，给服务端一个扩展名提示。
	Filename string `json:"filename,omitempty"`
	// Language 是 ISO-639-1 语言码，空表示服务端默认（zh）。
	Language string `json:"language,omitempty"`
	// Groups 是启用的词典分组；空/缺省表示不启用任何词典。
	Groups []string `json:"groups,omitempty"`
}

// TranscribeResponse 是 POST /transcribe 的响应。
type TranscribeResponse struct {
	Text   string   `json:"text"`
	Raw    string   `json:"raw"`
	Device string   `json:"device"`
	Groups []string `json:"groups"`
	Dur    float64  `json:"dur"`
}

// Health 是 GET /health 的响应。
type Health struct {
	OK      bool   `json:"ok"`
	Device  string `json:"device"`
	Model   string `json:"model"`
	Version string `json:"version,omitempty"`
	// Commit / Built 是服务端构建信息（老版本服务可能没有）。
	Commit string `json:"commit,omitempty"`
	Built  string `json:"built,omitempty"`
}

// DictPair 是一条确定性替换规则。
type DictPair struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Freq 是词频先验（越大越先被采用），可选。
	Freq int `json:"freq,omitempty"`
}

// DictGroup 是一个词典分组的内容。
type DictGroup struct {
	Vocab   []string   `json:"vocab"`
	Replace []DictPair `json:"replace"`
}

// DictStat 是分组摘要。
type DictStat struct {
	Replace int `json:"replace"`
	Vocab   int `json:"vocab"`
}

// DictView 同时承载 GET /dict 的两种响应形态：
//   - 不带 groups：Names + Common + Cache（摘要，不逐个加载分组）
//   - 带 groups：Groups + Replace + Vocab + PromptChars（生效视图）
type DictView struct {
	Groups      []string            `json:"groups,omitempty"`
	Replace     []DictPair          `json:"replace,omitempty"`
	Vocab       []string            `json:"vocab,omitempty"`
	PromptChars int                 `json:"prompt_chars,omitempty"`
	Names       []string            `json:"names,omitempty"`
	Common      *DictStat           `json:"common,omitempty"`
	Cache       *DictCacheStats     `json:"cache,omitempty"`
	Available   map[string]DictStat `json:"available,omitempty"`
	Hint        string              `json:"hint,omitempty"`
}

// DictCacheStats 是按需加载缓存的运行状态。
type DictCacheStats struct {
	Capacity  int   `json:"capacity"`
	Loaded    int   `json:"loaded"`
	Total     int   `json:"total"`
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
	Evictions int64 `json:"evictions"`
}

// DictPatch 是对单个分组的增量修改（无需先读全量）。
type DictPatch struct {
	AddVocab      []string   `json:"add_vocab,omitempty"`
	RemoveVocab   []string   `json:"remove_vocab,omitempty"`
	AddReplace    []DictPair `json:"add_replace,omitempty"`
	RemoveReplace []DictPair `json:"remove_replace,omitempty"`
}

// DictSnapshot 是整份词典（导出 / 导入）。
type DictSnapshot struct {
	Common *DictGroup           `json:"common,omitempty"`
	Groups map[string]DictGroup `json:"groups"`
}

// DictSearchHit 是一条搜索命中。
type DictSearchHit struct {
	Group string `json:"group"`
	Type  string `json:"type"`
	Word  string `json:"word,omitempty"`
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Freq  int    `json:"freq,omitempty"`
}

// DictRebuildReport 是索引重建结果。
type DictRebuildReport struct {
	Groups  int      `json:"groups"`
	Invalid []string `json:"invalid"`
	Pruned  []string `json:"pruned"`
	TookMS  int64    `json:"took_ms"`
}

// ---------------------------------------------------------------- Client

// Client 是服务客户端。
type Client struct {
	// BaseURL 形如 http://127.0.0.1:8788。
	BaseURL string
	// HTTP 可复用，便于连接池复用。
	HTTP *http.Client
}

// Option 用于定制 Client。
type Option func(*Client)

// WithHTTPClient 注入自定义 http.Client（例如带 trace 的场景）。
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.HTTP = h
		}
	}
}

// WithTimeout 设置超时（默认 60s）。
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.HTTP = &http.Client{Timeout: d}
		}
	}
}

// New 构造客户端。baseURL 末尾的 "/" 会被忽略。
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: DefaultTimeout},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Transcribe 提交一段音频的路径进行转写。
//
// Path 必须是服务端看得见的绝对路径；要跨机器调用请用 TranscribeFile，
// 或自己把字节填进 TranscribeRequest.Audio。
func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResponse, error) {
	var out TranscribeResponse
	if err := c.do(ctx, http.MethodPost, "/transcribe", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TranscribeFile 读本地文件并把字节内联上传，不需要服务端能访问这个路径。
//
// req 中的 Path/Audio/Filename 会被本地文件覆盖，其余字段（Language/Groups）照用。
func (c *Client) TranscribeFile(ctx context.Context, path string, req TranscribeRequest) (*TranscribeResponse, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("stt: 读取 %s 失败: %w", path, err)
	}
	req.Path = ""
	req.Audio = data
	req.Filename = filepath.Base(path)
	return c.Transcribe(ctx, req)
}

// Health 探活。注意服务端只有在模型加载完成后才会返回 ok=true。
func (c *Client) Health(ctx context.Context) (*Health, error) {
	var out Health
	if err := c.do(ctx, http.MethodGet, "/health", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetDict 查询词典。groups 为空时返回分组摘要。
func (c *Client) GetDict(ctx context.Context, groups []string) (*DictView, error) {
	path := "/dict"
	if len(groups) > 0 {
		path += "?groups=" + url.QueryEscape(strings.Join(groups, ","))
	}
	var out DictView
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ApplyRequest 是 POST /dict/apply 的请求体。
type ApplyRequest struct {
	// Text 是要处理的文本（通常是 transcribe 返回的 raw）。
	Text string `json:"text"`
	// Groups 是启用的词典分组；空表示由服务端默认分组决定。
	Groups []string `json:"groups,omitempty"`
}

// ApplyResponse 是 POST /dict/apply 的响应。
type ApplyResponse struct {
	// Text 是应用替换并去掉尾部标点后的结果。
	Text string `json:"text"`
	// Groups 是实际生效的分组。
	Groups []string `json:"groups"`
	// Matched 是实际命中的替换规则，便于排查。
	Matched []DictPair `json:"matched"`
}

// ApplyDict 对已有文本套用词典替换，不重新跑模型。
//
// 典型用法（先转写、后决定场景）：
//
//	tr, _ := c.Transcribe(ctx, stt.TranscribeRequest{Path: p})   // 不带 groups，拿 raw
//	// ……大模型判断这段是"家里"还是"工作"……
//	out, _ := c.ApplyDict(ctx, stt.ApplyRequest{Text: tr.Raw, Groups: []string{"home"}})
func (c *Client) ApplyDict(ctx context.Context, req ApplyRequest) (*ApplyResponse, error) {
	var out ApplyResponse
	if err := c.do(ctx, http.MethodPost, "/dict/apply", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PutDictGroup 整体替换一个分组（幂等），写入后立即生效。
func (c *Client) PutDictGroup(ctx context.Context, name string, body DictGroup) error {
	if body.Vocab == nil {
		body.Vocab = []string{}
	}
	if body.Replace == nil {
		body.Replace = []DictPair{}
	}
	return c.do(ctx, http.MethodPut, "/dict/"+url.PathEscape(name), body, nil)
}

// DeleteDictGroup 删除一个分组（分组不存在时也返回成功）。
func (c *Client) DeleteDictGroup(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/dict/"+url.PathEscape(name), nil, nil)
}

// PatchDictGroup 增量修改一个分组（加/删词与规则），不覆盖其他内容。
func (c *Client) PatchDictGroup(ctx context.Context, name string, p DictPatch) error {
	return c.do(ctx, http.MethodPatch, "/dict/"+url.PathEscape(name), p, nil)
}

// SearchDict 跳分组搜词/规则。groups 为空表示全量搜（服务端逐文件预筛）。
func (c *Client) SearchDict(ctx context.Context, query string, groups []string, limit int) ([]DictSearchHit, error) {
	q := url.Values{}
	q.Set("q", query)
	if len(groups) > 0 {
		q.Set("groups", strings.Join(groups, ","))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out struct {
		Hits []DictSearchHit `json:"hits"`
	}
	if err := c.do(ctx, http.MethodGet, "/dict/search?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Hits, nil
}

// ExportDict 导出整份词典（备份 / 迁移 / 交给大模型查看全貌）。
func (c *Client) ExportDict(ctx context.Context) (*DictSnapshot, error) {
	var out DictSnapshot
	if err := c.do(ctx, http.MethodGet, "/dict/export", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ImportDict 批量导入。mode 为 "merge"（默认，只覆盖给出的分组）或 "replace"（删除快照外的分组）。
func (c *Client) ImportDict(ctx context.Context, snap DictSnapshot, mode string) error {
	body := struct {
		Mode string `json:"mode,omitempty"`
		DictSnapshot
	}{Mode: mode, DictSnapshot: snap}
	return c.do(ctx, http.MethodPost, "/dict/import", body, nil)
}

// RebuildDict 重建索引（重扫目录、校验文件、清理失效缓存）。
func (c *Client) RebuildDict(ctx context.Context) (*DictRebuildReport, error) {
	var out DictRebuildReport
	if err := c.do(ctx, http.MethodPost, "/dict/rebuild", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------------------------------------------------------- 内部实现

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("stt: 序列化请求失败: %w", err)
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("stt: 构造请求失败: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	res, err := c.HTTP.Do(req)
	if err != nil {
		// 服务不可用必须显式失败，调用方自行决定如何处理（验收 A7）。
		return &Error{Message: err.Error(), kind: ErrServiceUnavailable}
	}
	defer res.Body.Close()

	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("stt: 读取响应失败: %w", err)
	}

	if res.StatusCode >= 400 {
		return newHTTPError(res.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("stt: 解析响应失败: %w（body=%s）", err, truncate(string(data)))
	}
	return nil
}

func newHTTPError(status int, data []byte) error {
	var payload struct {
		Error string `json:"error"`
	}
	msg := truncate(string(data))
	if err := json.Unmarshal(data, &payload); err == nil && payload.Error != "" {
		msg = payload.Error
	}

	var kind error
	switch {
	case status == http.StatusBadRequest && strings.Contains(msg, "input not found"):
		kind = ErrNotFound
	case status == http.StatusBadRequest:
		kind = ErrBadRequest
	case status == http.StatusServiceUnavailable:
		kind = ErrServiceUnavailable
	case status >= 500:
		kind = ErrTranscribe
	default:
		kind = ErrBadRequest
	}
	return &Error{Status: status, Message: msg, kind: kind}
}

func truncate(s string) string {
	const max = 512
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
