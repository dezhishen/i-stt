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
	"strings"
	"time"

	"github.com/dezhishen/i-stt/internal/asr"
	"github.com/dezhishen/i-stt/internal/audio"
	"github.com/dezhishen/i-stt/internal/dict"
)

const (
	maxBodyBytes = 1 << 20 // 1MB
	defaultLang  = "zh"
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
	// DefaultGroups 是请求没带 groups 时使用的分组（STT_DEFAULT_GROUPS）。
	DefaultGroups []string
	Log           *slog.Logger
}

// Server 是 HTTP 服务。
type Server struct {
	dict       *dict.Engine
	asr        asr.Backend
	decoder    Decoder
	basePrompt string
	version    string
	defaults   []string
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
		defaults:   opts.DefaultGroups,
		log:        log.With("component", "http"),
		mux:        http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /transcribe", s.handleTranscribe)
	s.mux.HandleFunc("GET /dict", s.handleGetDict)
	s.mux.HandleFunc("POST /dict/apply", s.handleApplyDict)
	s.mux.HandleFunc("PUT /dict/{group}", s.handlePutDict)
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
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	info := s.asr.Info()
	writeJSON(w, http.StatusOK, healthResponse{
		OK:      true,
		Device:  info.Device,
		Model:   info.Model,
		Version: s.version,
	})
}

// ------------------------------------------------------------ /transcribe

type transcribeRequest struct {
	Path     string   `json:"path"`
	Language string   `json:"language"`
	Groups   []string `json:"groups"`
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
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		writeError(w, http.StatusBadRequest, "input not found: path 不能为空")
		return
	}

	// 1) 音频解码（silk → ffmpeg → 16k f32）
	decoded, err := s.decoder.Decode(r.Context(), req.Path)
	if err != nil {
		s.writeAudioError(w, err)
		return
	}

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
	raw, err := s.asr.Transcribe(r.Context(), decoded.Samples, asr.Options{Language: lang, Prompt: prompt})
	if err != nil {
		s.log.Error("推理失败", "err", err, "path", req.Path, "took", time.Since(started))
		writeError(w, http.StatusInternalServerError, "Transcribe: "+err.Error())
		return
	}

	// 4) 词典替换 + 去尾部标点（DESIGN.md §5.4）
	raw = strings.TrimSpace(raw)
	text := s.dict.Apply(view.Groups, raw)

	writeJSON(w, http.StatusOK, transcribeResponse{
		Text:   text,
		Raw:    raw,
		Device: info.Device,
		Groups: view.Groups,
		Dur:    roundDur(decoded.Duration()),
	})
	s.log.Info("转写完成",
		"took", time.Since(started).Round(time.Millisecond).String(),
		"dur", fmt.Sprintf("%.2f", decoded.Duration()),
		"device", info.Device,
		"lang", lang,
		"groups", view.Groups,
		"chars", len([]rune(text)),
	)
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

func (s *Server) handleGetDict(w http.ResponseWriter, r *http.Request) {
	groups := parseGroups(r.URL.Query()["groups"])
	if len(groups) == 0 {
		available, _ := s.dict.Summary()
		if available == nil {
			available = map[string]dict.GroupStat{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"available": available,
			"hint":      "用 ?groups=home,common 查看生效内容",
		})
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
		if errors.Is(err, dict.ErrInvalidGroupName) || errors.Is(err, dict.ErrInvalidGroup) {
			writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
			return
		}
		s.log.Error("写入词典失败", "group", group, "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group, "groups": names})
}

func (s *Server) handleDeleteDict(w http.ResponseWriter, r *http.Request) {
	group := r.PathValue("group")

	names, err := s.dict.Delete(group)
	if err != nil {
		if errors.Is(err, dict.ErrInvalidGroupName) {
			writeError(w, http.StatusBadRequest, "BadRequest: "+err.Error())
			return
		}
		s.log.Error("删除词典失败", "group", group, "err", err)
		writeError(w, http.StatusInternalServerError, "Dict: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group, "groups": names})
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
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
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
