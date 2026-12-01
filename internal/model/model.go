// Package model 负责模型文件的校验与自动下载（DESIGN.md §7）。
//
// 两件事：
//   - 校验：看 magic 判断是不是真的 ggml/gguf，而不是半截文件或被网关换成的 HTML
//   - 下载：先写 .part，校验通过才 rename，失败一律不留残骸
//
// 不做"猜源 + 静默降级"：默认源就是 whisper.cpp 官方仓库，下载失败直接把原因
// 抛给上层，由调用方决定是否阻断启动。
package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultMinBytes 是最小的可信模型文件大小。
// 最小的 whisper 模型（ggml-tiny）也有 70 MB 量级，1 MiB 以下的必然不是完整模型。
const DefaultMinBytes = 1 << 20

// ErrNotModel 表示文件存在但不是合法模型。
var ErrNotModel = errors.New("model: 不是合法的 ggml/gguf 模型文件")

// Spec 描述一次"确保模型就位"的期望。
type Spec struct {
	Path     string       // 目标文件绝对路径
	URL      string       // 下载地址；Path 已存在且合法时不会用到
	SHA256   string       // 可选：十六进制摘要（大小写不敏感）
	MinBytes int64        // 可选：最小大小，0 用 DefaultMinBytes
	Log      *slog.Logger // 可选：进度日志
}

// Result 是 Ensure 的结果。
type Result struct {
	Path       string
	Downloaded bool
	Bytes      int64
	Source     string
	Took       time.Duration
}

// Validate 校验文件是不是可用的模型：magic、大小，可选 sha256。
func Validate(path, wantSHA256 string, minBytes int64) error {
	if minBytes <= 0 {
		minBytes = DefaultMinBytes
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%w: %s 是目录", ErrNotModel, path)
	}
	if st.Size() < minBytes {
		return fmt.Errorf("%w: %s 只有 %d 字节（至少 %d）", ErrNotModel, path, st.Size(), minBytes)
	}

	var head [4]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return fmt.Errorf("%w: %s 读不出 magic: %v", ErrNotModel, path, err)
	}
	if !magicOK(head[:]) {
		return fmt.Errorf("%w: %s 的 magic 是 % x，期望 ggml/GGUF（两种字节序均可）",
			ErrNotModel, path, head[:])
	}

	if wantSHA256 != "" {
		got, err := fileSHA256(f)
		if err != nil {
			return err
		}
		if got != strings.ToLower(wantSHA256) {
			return fmt.Errorf("model: %s 的 sha256 不匹配：期望 %s，实际 %s",
				path, strings.ToLower(wantSHA256), got)
		}
	}
	return nil
}

// Ensure 保证 Path 是可用模型：已存在且合法就直接返回，否则按 URL 下载。
func Ensure(ctx context.Context, s Spec) (Result, error) {
	if s.Path == "" {
		return Result{}, errors.New("model: Path 不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return Result{}, fmt.Errorf("model: 无法创建模型目录: %w", err)
	}

	if err := Validate(s.Path, s.SHA256, s.MinBytes); err == nil {
		st, statErr := os.Stat(s.Path)
		var size int64
		if statErr == nil {
			size = st.Size()
		}
		return Result{Path: s.Path, Bytes: size, Source: "本地"}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		// 文件在但不可用（半截 / 被 HTML 顶替）：当作需要重下
		logf(s.Log, slog.LevelWarn, "本地模型不可用，重新下载", "path", s.Path, "err", err)
	}

	start := time.Now()
	n, err := download(ctx, s)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Path:       s.Path,
		Downloaded: true,
		Bytes:      n,
		Source:     s.URL,
		Took:       time.Since(start),
	}, nil
}

func download(ctx context.Context, s Spec) (int64, error) {
	if s.URL == "" {
		return 0, fmt.Errorf("model: %s 不存在，且没有可用的下载地址（设 STT_MODEL_URL）", s.Path)
	}

	tmp := s.Path + ".part"
	_ = os.Remove(tmp)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return 0, fmt.Errorf("model: 下载地址非法 %q: %w", s.URL, err)
	}
	resp, err := newClient().Do(req)
	if err != nil {
		// err 里嵌的是重定向后的签名 URL（几百字符），只报原始地址与真正原因
		return 0, fmt.Errorf("model: 下载失败 %s: %v", trimURL(s.URL), unwrapFetchErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("model: 下载失败 %s: HTTP %d", trimURL(s.URL), resp.StatusCode)
	}

	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("model: 无法写入 %s: %w", tmp, err)
	}
	// 出错路径统一清理：要么 rename 成功，要么不留 .part
	committed := false
	defer func() {
		_ = f.Close()
		if !committed {
			_ = os.Remove(tmp)
		}
	}()

	src := io.Reader(resp.Body)
	if s.Log != nil {
		src = &progressReader{
			r:     resp.Body,
			total: resp.ContentLength,
			log:   s.Log,
			url:   s.URL,
		}
	}
	n, err := io.Copy(f, src)
	if err != nil {
		return 0, fmt.Errorf("model: 下载中断 %s（已写入 %s）: %v", trimURL(s.URL), HumanBytes(n), unwrapFetchErr(err))
	}
	if resp.ContentLength > 0 && n != resp.ContentLength {
		return 0, fmt.Errorf("model: 下载不完整 %s：收到 %s，预期 %s",
			trimURL(s.URL), HumanBytes(n), HumanBytes(resp.ContentLength))
	}
	if err := f.Sync(); err != nil {
		return 0, fmt.Errorf("model: 落盘失败 %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("model: 关闭 %s 失败: %w", tmp, err)
	}

	if err := Validate(tmp, s.SHA256, s.MinBytes); err != nil {
		return 0, fmt.Errorf("model: 下载到的文件不可用: %w", err)
	}
	// 并发下载时别人可能已经放好了：目标已合法就丢弃这份，保持幂等。
	// 注意必须校验，否则会把刚下好的文件当成"已存在"而留下旧的损坏文件。
	if err := Validate(s.Path, s.SHA256, s.MinBytes); err == nil {
		_ = os.Remove(tmp)
		committed = true
		return n, nil
	}
	if err := os.Rename(tmp, s.Path); err != nil {
		return 0, fmt.Errorf("model: 无法写入 %s: %w", s.Path, err)
	}
	committed = true
	return n, nil
}

// newClient 只限制连接/首包时间，不限制总时长——模型有几百 MB。
func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// progressReader 每 progressInterval 打一条进度，避免刷屏。
type progressReader struct {
	r     io.Reader
	total int64
	read  int64
	log   *slog.Logger
	url   string
	last  time.Time
	lastN int64
}

const progressInterval = 5 * time.Second

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	now := time.Now()
	if p.last.IsZero() {
		p.last, p.lastN = now, p.read
		return n, err
	}
	if now.Sub(p.last) < progressInterval {
		return n, err
	}
	speed := float64(p.read-p.lastN) / now.Sub(p.last).Seconds()
	attrs := []any{"read", HumanBytes(p.read), "speed", HumanBytes(int64(speed)) + "/s"}
	if p.total > 0 {
		attrs = append(attrs,
			"total", HumanBytes(p.total),
			"percent", fmt.Sprintf("%.1f%%", float64(p.read)*100/float64(p.total)))
	}
	p.log.Info("模型下载中", attrs...)
	p.last, p.lastN = now, p.read
	return n, err
}

func magicOK(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	// 字节序陷阱：whisper.cpp 的转换脚本写的是 struct.pack("i", 0x67676d6c)，
	// little-endian 落盘后真实文件头是 "lmgg"，不是 "ggml"。
	// GGUF 则是 memcpy("GGUF")，落盘就是 "GGUF"。两种顺序都接受，
	// 不把官方模型误判成非法文件；四个字节的 magic 误判概率可忽略。
	var head [4]byte
	copy(head[:], b[:4])
	for _, m := range [][4]byte{
		{'g', 'g', 'm', 'l'}, {'l', 'm', 'g', 'g'},
		{'g', 'g', 'm', 'f'}, {'f', 'm', 'g', 'g'},
		{'g', 'g', 'j', 't'}, {'t', 'j', 'g', 'g'},
		{'G', 'G', 'U', 'F'}, {'F', 'U', 'G', 'G'},
	} {
		if head == m {
			return true
		}
	}
	return false
}

func fileSHA256(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func logf(l *slog.Logger, level slog.Level, msg string, args ...any) {
	if l != nil {
		l.Log(context.Background(), level, msg, args...)
	}
}

// unwrapFetchErr 去掉 *url.Error 里那段（被重定向后的、带签名的）URL。
func unwrapFetchErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// trimURL 只保留 scheme://host/path，丢掉 query/fragment。
func trimURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

// HumanBytes 把字节数格式化成给人看的字符串。
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	v := float64(n)
	i := -1
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
