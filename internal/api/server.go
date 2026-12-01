// Package api 实现 DESIGN.md §4 的 HTTP 契约。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dezhishen/i-stt/internal/asr"
	"github.com/dezhishen/i-stt/internal/audio"
	"github.com/dezhishen/i-stt/internal/dict"
)

const (
	maxBodyBytes = 1 << 20 // 1MB：词典等 JSON 接口的上限
	// defaultMaxUpload 是内联上传音频的默认上限（STT_MAX_UPLOAD 可覆盖）。
	// 300s 的 silk/opus 语音消息通常不到 1MB，32MB 已经宽很多。
	defaultMaxUpload = 32 << 20
	defaultLang      = "zh"
)

// Decoder 把任意音频解码为 16k 单声道 float32。
// 抽象成接口是为了让 HTTP 层可以脱离 ffmpeg 做单元测试。
type Decoder interface {
	Decode(ctx context.Context, path string) (*audio.Audio, error)
}

// Options 是 Server 的依赖集合。
type Options struct {
	Dict       *dict.Engine
	ASR        asr.Backend
	Decoder    Decoder
	BasePrompt string
	Version    string
	// Commit / Built 是构建信息，跟 Version 一起回给 /health，方便定位“这个镜像到底是哪个提交”。
	Commit string
	Built  string
	// DefaultGroups 是请求没带 groups 时使用的分组（STT_DEFAULT_GROUPS）。
	DefaultGroups []string
	// MaxUpload 是内联上传音频（audio 字段）的上限，0 用 defaultMaxUpload。
	MaxUpload int64
	Log       *slog.Logger
}

// Server 是 HTTP 服务。
type Server struct {
	dict       *dict.Engine
	asr        asr.Backend
	decoder    Decoder
	basePrompt string
	version    string
	commit     string
	built      string
	defaults   []string
	maxUpload  int64
	log        *slog.Logger
	mux        *http.ServeMux
}

// New 构造服务并注册路由。
func New(opts Options) *Server {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Server{
		dict:       opts.Dict,
		asr:        opts.ASR,
		decoder:    opts.Decoder,
		basePrompt: opts.BasePrompt,
		version:    opts.Version,
		commit:     opts.Commit,
		built:      opts.Built,
		defaults:   opts.DefaultGroups,
		maxUpload:  opts.MaxUpload,
		log:        log.With("component", "http"),
		mux:        http.NewServeMux(),
	}
	if s.maxUpload <= 0 {
		s.maxUpload = defaultMaxUpload
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /transcribe", s.handleTranscribe)
	s.mux.HandleFunc("GET /dict", s.handleGetDict)
	s.mux.HandleFunc("GET /dict/export", s.handleExportDict)
	s.mux.HandleFunc("GET /dict/stats", s.handleDictStats)
	s.mux.HandleFunc("GET /dict/search", s.handleSearchDict)
	s.mux.HandleFunc("POST /dict/apply", s.handleApplyDict)
	s.mux.HandleFunc("POST /dict/import", s.handleImportDict)
	s.mux.HandleFunc("POST /dict/rebuild", s.handleRebuildDict)
	s.mux.HandleFunc("PUT /dict/{group}", s.handlePutDict)
	s.mux.HandleFunc("PATCH /dict/{group}", s.handlePatchDict)
	s.mux.HandleFunc("DELETE /dict/{group}", s.handleDeleteDict)
	return s
}

// Handler 返回带 panic 兜底与访问日志的 handler。
func (s *Server) Handler() http.Handler { return s.recoverer(s.accessLog(s.mux)) }

// ---------------------------------------------------------------- /health

type healthResponse struct {
	OK      bool   `json:"ok"`
	Device  string `json:"device"`
	Model   string `json:"model"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Built   string `json:"built,omitempty"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	info := s.asr.Info()
	writeJSON(w, http.StatusOK, healthResponse{
		OK:      true,
		Device:  info.Device,
		Model:   info.Model,
		Version: s.version,
		Commit:  s.commit,
		Built:   s.built,
	})
}

// ------------------------------------------------------------ /transcribe

type transcribeRequest struct {
	// Path 是服务端可见的绝对路径；与 Audio 二选一。
	Path string `json:"path"`
	// Audio 是音频字节（JSON 里走 base64）。用于完全远程调用，
	// 客户端不需要能访问服务端文件系统。与 Path 二选一。
	Audio []byte `json:"audio"`
	// Filename 只用于内联上传：给临时文件留个扩展名，方便 ffmpeg 探测。
	Filename string   `json:"filename"`
	Language string   `json:"language"`
	Groups   []string `json:"groups"`
}

// Input 是日志里描述输入的短标签：路径原样，内联上传只说大小与文件名。
func (r transcribeRequest) Input() string {
	if len(r.Audio) == 0 {
		return r.Path
	}
	name := r.Filename
	if name == "" {
		name = "audio"
	}
	return fmt.Sprintf("inline:%s(%s)", name, humanBytes(int64(len(r.Audio))))
}

type transcribeResponse struct {
	Text   string   `json:"text"`
	Raw    string   `json:"raw"`
	Device string   `json:"device"`
	Groups []string `json:"groups"`
	Dur    float64  `json:"dur"`
}

func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	started := time.Now()

	var req transcribeRequest
	// 内联上传时 body 会大很多：base64 膨胀 4/3，再留 4KB 给其他字段。
	limit := s.maxUpload*4/3 + 4096
	if err := decodeJSONLimit(w, r, &req, false, limit); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("PayloadTooLarge: 音频超过 STT_MAX_UPLOAD（%s），或 path 与 audio 同时给出", humanBytes(s.maxUpload)))
			return
		}
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}

	hasPath := strings.TrimSpace(req.Path) != ""
	hasAudio := len(req.Audio) > 0
	switch {
	case hasPath && hasAudio:
		writeError(w, http.StatusBadRequest, "BadRequest: path 与 audio 只能二选一")
		return
	case !hasPath && !hasAudio:
		writeError(w, http.StatusBadRequest, "input not found: 需要 path（服务端可见的绝对路径）或 audio（base64 音频字节）")
		return
	case hasAudio && int64(len(req.Audio)) > s.maxUpload:
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("PayloadTooLarge: 音频 %s 超过 STT_MAX_UPLOAD（%s）",
				humanBytes(int64(len(req.Audio))), humanBytes(s.maxUpload)))
		return
	}

	// 内联上传：落到临时文件，交给解码器走同一条管线，用完即删。
	inputPath := req.Path
	if hasAudio {
		path, cleanup, err := writeUploadedAudio(req.Audio, req.Filename)
		if err != nil {
			s.log.Error("写入上传音频失败", "err", err)
			writeError(w, http.StatusInternalServerError, "Transcribe: 无法暂存上传音频")
			return
		}
		defer cleanup()
		inputPath = path
	}

	// 1) 音频解码（silk → ffmpeg → 16k f32）
	decoded, err := s.decoder.Decode(r.Context(), inputPath)
	if err != nil {
		s.writeAudioError(w, err)
		return
	}
	decodeTook := time.Since(started)

	// 2) 词典：显式指定的分组优先；没指定则回退到服务端默认分组（STT_DEFAULT_GROUPS）
	groups := req.Groups
	if len(groups) == 0 {
		groups = s.defaults
	}
	view := s.dict.View(groups)
	prompt, dropped := asr.BuildPrompt(s.basePrompt, view.Vocab)
	if dropped > 0 {
		s.log.Warn("词表超出提示词预算，已截断", "dropped", dropped, "groups", view.Groups)
	}

	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = defaultLang
	}

	// 3) 推理
	info := s.asr.Info()
	inferStart := time.Now()
	raw, err := s.asr.Transcribe(r.Context(), decoded.Samples, asr.Options{Language: lang, Prompt: prompt})
	if err != nil {
		s.log.Error("推理失败", "err", err, "input", req.Input(), "took", time.Since(started))
		writeError(w, http.StatusInternalServerError, "Transcribe: "+err.Error())
		return
	}
	inferTook := time.Since(inferStart)

	// 4) 词典替换 + 去首尾标点（DESIGN.md §5.4）
	// raw 保留模型原样（含标点），便于对照调试词典规则。
	raw = strings.TrimSpace(raw)
	text := s.dict.Apply(view.Groups, raw)

	writeJSON(w, http.StatusOK, transcribeResponse{
		Text:   text,
		Raw:    raw,
		Device: info.Device,
		Groups: view.Groups,
		Dur:    roundDur(decoded.Duration()),
	})
	// decode / infer 分开记：短语音的耗时大头在 encoder（whisper 按 30s 窗口算），
	// rtf > 1 通常意味着没走 GPU 或 audio_ctx 没收窄（DESIGN.md §10.4）。
	attrs := []any{
		"took", time.Since(started).Round(time.Millisecond).String(),
		"decode_ms", decodeTook.Milliseconds(),
		"infer_ms", inferTook.Milliseconds(),
		"dur", fmt.Sprintf("%.2f", decoded.Duration()),
		"device", info.Device,
		"lang", lang,
		"groups", view.Groups,
		"chars", len([]rune(text)),
	}
	if d := decoded.Duration(); d > 0 {
		attrs = append(attrs, "rtf", fmt.Sprintf("%.2f", time.Since(started).Seconds()/d))
	}
	s.log.Info("转写完成", attrs...)
}

func (s *Server) writeAudioError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, audio.ErrInputNotFound):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, audio.ErrTooLong):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error("音频解码失败", "err", err)
		writeError(w, http.StatusInternalServerError, "Decode: "+err.Error())
	}
}

// ---------------------------------------------------------------- /dict

// 摘要：分组名 + 常用词典规模 + 缓存状态。分组可能很多，默认不逐个加载。
// ?stats=1 时才返回每个分组的规则数（O(分组数)，会逐一读取文件）。
func (s *Server) handleGetDict(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	groups := parseGroups(q["groups"])
	if len(groups) == 0 {
		common := s.dict.Common()
		resp := map[string]any{
			"names":  s.dict.Names(),
			"common": dict.GroupStat{Vocab: len(common.Vocab), Replace: len(common.Replace)},
			"cache":  s.dict.Stats(),
			"hint":   "用 ?groups=hermes-home 查看生效内容；?stats=1 附带每个分组的规则数",
		}
		if q.Get("stats") == "1" {
			available, _ := s.dict.Summary()
			resp["available"] = available
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	view := s.dict.View(groups)
	prompt, _ := asr.BuildPrompt(s.basePrompt, view.Vocab)
	writeJSON(w, http.StatusOK, map[string]any{
		"groups":       view.Groups,
		"replace":      view.Replace,
		"vocab":        view.Vocab,
		"prompt_chars": asr.PromptRunes(prompt),
	})
}

// GET /dict/export：导出整份词典（含常用词典），用于备份/迁移/给大模型看全貌。
func (s *Server) handleExportDict(w http.ResponseWriter, r *http.Request) {
	snap, err := s.dict.Export()
	if err != nil {
		s.log.Error("导出词典失败", "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// GET /dict/stats：运行状态（索引规模 + 缓存命中/淘汰），用于治理观测。
func (s *Server) handleDictStats(w http.ResponseWriter, r *http.Request) {
	common := s.dict.Common()
	writeJSON(w, http.StatusOK, map[string]any{
		"cache":  s.dict.Stats(),
		"common": dict.GroupStat{Vocab: len(common.Vocab), Replace: len(common.Replace)},
		"dir":    s.dict.Dir(),
	})
}

// GET /dict/search：跨分组搜词/规则，回答"这条规则是不是已经有了、在哪个组"。
func (s *Server) handleSearchDict(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	groups := parseGroups(q["groups"])
	limit, _ := strconv.Atoi(q.Get("limit"))

	hits, err := s.dict.Search(q.Get("q"), groups, limit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query": q.Get("q"),
		"count": len(hits),
		"hits":  hits,
	})
}

// POST /dict/import：批量导入。mode=merge（默认）只覆盖给出的分组，replace 会删除快照外的分组。
func (s *Server) handleImportDict(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
		dict.Snapshot
	}
	if err := decodeJSON(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}
	names, err := s.dict.Import(req.Snapshot, req.Mode)
	if err != nil {
		if errors.Is(err, dict.ErrInvalidGroup) || errors.Is(err, dict.ErrInvalidGroupName) {
			writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
			return
		}
		s.log.Error("导入词典失败", "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": names})
}

// POST /dict/rebuild：重建索引（重扫目录、校验文件、清理失效缓存）。
func (s *Server) handleRebuildDict(w http.ResponseWriter, r *http.Request) {
	rep, err := s.dict.Rebuild()
	if err != nil {
		s.log.Error("重建词典索引失败", "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// POST /dict/apply：对已有文本只做 replace + 去尾部标点，不跑模型。
//
// 用途：调用方往往要**先**看到文本，才知道该用哪一组替换规则（例如 Hermes 先转写，
// 再由大模型判断这段是在聊家里还是工作）。重跑 whisper 代价太大，这里只做字符串处理。
type applyRequest struct {
	Text   string   `json:"text"`
	Groups []string `json:"groups"`
}

type applyResponse struct {
	Text    string      `json:"text"`
	Groups  []string    `json:"groups"`
	Matched []dict.Pair `json:"matched"`
}

func (s *Server) handleApplyDict(w http.ResponseWriter, r *http.Request) {
	var req applyRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeError(w, http.StatusBadRequest, "BadRequest: text 不能为空")
		return
	}

	groups := req.Groups
	if len(groups) == 0 {
		groups = s.defaults
	}
	view := s.dict.View(groups)
	text, matched := s.dict.ApplyDetailed(view.Groups, req.Text)

	if matched == nil {
		matched = []dict.Pair{}
	}
	writeJSON(w, http.StatusOK, applyResponse{Text: text, Groups: view.Groups, Matched: matched})
}

func (s *Server) handlePutDict(w http.ResponseWriter, r *http.Request) {
	group := r.PathValue("group")

	var body dict.Group
	if err := decodeJSON(w, r, &body, true); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}

	names, err := s.dict.Put(group, body)
	if err != nil {
		if s.writeDictError(w, err) {
			return
		}
		s.log.Error("写入词典失败", "group", group, "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group, "groups": names})
}

// PATCH /dict/{group}：增量修改（加/删词、加/删规则），不覆盖分组里的其他内容。
// 这是给大模型治理用的主力接口：不必先读全量 JSON 再整组写回。
func (s *Server) handlePatchDict(w http.ResponseWriter, r *http.Request) {
	group := r.PathValue("group")

	var body dict.Patch
	if err := decodeJSON(w, r, &body, true); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}

	g, err := s.dict.Patch(group, body)
	if err != nil {
		if s.writeDictError(w, err) {
			return
		}
		s.log.Error("增量修改词典失败", "group", group, "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"group":   group,
		"vocab":   len(g.Vocab),
		"replace": len(g.Replace),
	})
}

func (s *Server) handleDeleteDict(w http.ResponseWriter, r *http.Request) {
	group := r.PathValue("group")

	names, err := s.dict.Delete(group)
	if err != nil {
		if s.writeDictError(w, err) {
			return
		}
		s.log.Error("删除词典失败", "group", group, "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group, "groups": names})
}

// writeDictError 把词典包的校验错误映射成 400；返回 true 表示已写响应。
func (s *Server) writeDictError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, dict.ErrInvalidGroupName) || errors.Is(err, dict.ErrInvalidGroup) {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return true
	}
	return false
}

// ---------------------------------------------------------------- 辅助函数

// parseGroups 同时支持 ?groups=a,b 与 ?groups=a&groups=b。
func parseGroups(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// decodeJSON 解析请求体。strict=true 时拒绝未知字段（用于词典这种契约很紧的接口）。
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, strict bool) error {
	return decodeJSONLimit(w, r, dst, strict, maxBodyBytes)
}

// decodeJSONLimit 同 decodeJSON，但可以放宽请求体上限（转写接口要收音频）。
func decodeJSONLimit(w http.ResponseWriter, r *http.Request, dst any, strict bool, limit int64) error {
	if limit > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	dec := json.NewDecoder(r.Body)
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("请求体为空")
		}
		return err
	}
	return nil
}

// writeUploadedAudio 把内联上传的音频落到临时文件，返回路径与清理函数。
//
// 保留扩展名只是为了 ffmpeg 探测方便；silk 靠文件头识别，与扩展名无关。
func writeUploadedAudio(data []byte, name string) (string, func(), error) {
	ext := strings.ToLower(filepath.Ext(filepath.Base(name)))
	if len(ext) < 2 || len(ext) > 12 || strings.ContainsAny(ext, `/\`) {
		ext = ".bin"
	}
	f, err := os.CreateTemp("", "stt-upload-*"+ext)
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", nil, err
	}
	return path, func() { _ = os.Remove(path) }, nil
}

// humanBytes 只用于错误信息，避免为了格式化再引一个包。
func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB"}
	v := float64(n)
	i := -1
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func roundDur(d float64) float64 {
	return float64(int64(d*100+0.5)) / 100
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Debug("请求",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"took", time.Since(started).Round(time.Millisecond).String(),
		)
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "err", v, "path", r.URL.Path)
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("Internal: %v", v))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status  int
	written bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.written {
		return
	}
	r.written = true
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.written = true
	return r.ResponseWriter.Write(b)
}
