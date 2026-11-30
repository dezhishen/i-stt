// Package audio 负责把任意音频（含微信 silk）解码成 whisper 需要的
// 16kHz / 单声道 / float32 PCM（DESIGN.md §2 R1、§13 audio.go）。
//
// 管线：
//
//	silk  → silk_v3_decoder → 裸 s16le(24k) ┐
//	其他  →                               ├→ ffmpeg → f32le 16k mono
//	                        ffmpeg 直接解码 ┘
package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// TargetRate 是 whisper 要求的采样率。
const TargetRate = 16000

// ErrInputNotFound 对应 HTTP 400：路径不存在 / 非绝对路径。
var ErrInputNotFound = errors.New("input not found")

// ErrTooLong 表示音频超过 STT_MAX_DURATION。
var ErrTooLong = errors.New("audio too long")

// ErrDecode 表示音频解码失败（对应 HTTP 500）。
var ErrDecode = errors.New("decode failed")

// Audio 是解码后的音频。
type Audio struct {
	Samples    []float32
	SampleRate int
}

// Duration 返回音频时长（秒）。
func (a *Audio) Duration() float64 {
	if a == nil || a.SampleRate <= 0 {
		return 0
	}
	return float64(len(a.Samples)) / float64(a.SampleRate)
}

// Decoder 调用外部 ffmpeg / silk 解码器完成格式归一化。
type Decoder struct {
	FFmpeg      string
	SilkDecoder string
	SilkRate    int
	MaxDuration time.Duration
}

// New 构造解码器。
func New(ffmpegBin, silkBin string, silkRate int, maxDuration time.Duration) *Decoder {
	return &Decoder{
		FFmpeg:      ffmpegBin,
		SilkDecoder: silkBin,
		SilkRate:    silkRate,
		MaxDuration: maxDuration,
	}
}

// Check 在启动阶段校验外部依赖。
// ffmpeg 缺失是致命错误；silk 解码器缺失只是告警（非 silk 音频仍可用），
// 但真正收到 silk 请求时会显式失败，不会静默降级。
func (d *Decoder) Check() (warnings []string, err error) {
	if _, err := exec.LookPath(d.FFmpeg); err != nil {
		return nil, fmt.Errorf("audio: 找不到 ffmpeg (%q): %w", d.FFmpeg, err)
	}
	if d.SilkDecoder == "" {
		warnings = append(warnings, "未配置 STT_SILK_DECODER，silk 音频将无法处理")
		return warnings, nil
	}
	if _, err := exec.LookPath(d.SilkDecoder); err != nil {
		warnings = append(warnings, fmt.Sprintf("找不到 silk 解码器 %q，silk 音频将无法处理（scripts/build-silk.sh 可编译）", d.SilkDecoder))
	}
	return warnings, nil
}

// Decode 读取 path 并归一化成 16k 单声道 float32。
func (d *Decoder) Decode(ctx context.Context, path string) (*Audio, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: %s（必须是容器内可见的绝对路径）", ErrInputNotFound, path)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInputNotFound, path)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%w: %s（是目录）", ErrInputNotFound, path)
	}

	silk, err := isSilkFile(path)
	if err != nil {
		return nil, err
	}

	if silk {
		return d.decodeSilk(ctx, path)
	}
	return d.decodeWithFFmpeg(ctx, []string{"-i", path})
}

// decodeSilk 先用 silk_v3_decoder 解成裸 PCM，再交给 ffmpeg 重采样。
func (d *Decoder) decodeSilk(ctx context.Context, path string) (*Audio, error) {
	if d.SilkDecoder == "" {
		return nil, fmt.Errorf("%w: 收到 silk 音频但未配置 STT_SILK_DECODER", ErrDecode)
	}
	if _, err := exec.LookPath(d.SilkDecoder); err != nil {
		return nil, fmt.Errorf("%w: 找不到 silk 解码器 %q", ErrDecode, d.SilkDecoder)
	}

	tmp, err := os.CreateTemp("", "stt-silk-*.pcm")
	if err != nil {
		return nil, fmt.Errorf("%w: 无法创建临时文件: %v", ErrDecode, err)
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)

	// 约定：decoder <input.silk> <output.pcm>，输出裸 s16le / STT_SILK_RATE / 单声道。
	cmd := exec.CommandContext(ctx, d.SilkDecoder, path, tmpName)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: silk 解码失败: %v: %s", ErrDecode, err, tail(stderr.String()))
	}

	args := []string{
		"-f", "s16le",
		"-ar", fmt.Sprint(d.SilkRate),
		"-ac", "1",
		"-i", tmpName,
	}
	return d.decodeWithFFmpeg(ctx, args)
}

// decodeWithFFmpeg 在 inputArgs 之后再拼接输出参数，读 stdout 得到 f32le。
func (d *Decoder) decodeWithFFmpeg(ctx context.Context, inputArgs []string) (*Audio, error) {
	maxSamples := int64(d.MaxDuration.Seconds()) * TargetRate
	if maxSamples <= 0 {
		maxSamples = 300 * TargetRate
	}
	// 多留 1 秒用于判定"超长"，避免恰好等于上限时误报。
	limitBytes := (maxSamples + TargetRate) * 4

	args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error"},
		inputArgs...)
	args = append(args,
		"-vn",
		"-t", fmt.Sprintf("%d", int64(d.MaxDuration.Seconds())+1),
		"-f", "f32le",
		"-acodec", "pcm_f32le",
		"-ac", "1",
		"-ar", fmt.Sprint(TargetRate),
		"-",
	)

	cmd := exec.CommandContext(ctx, d.FFmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecode, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: 无法启动 ffmpeg: %v", ErrDecode, err)
	}

	raw, readErr := io.ReadAll(io.LimitReader(stdout, limitBytes+4096))
	waitErr := cmd.Wait()
	if waitErr != nil {
		return nil, fmt.Errorf("%w: ffmpeg: %v: %s", ErrDecode, waitErr, tail(stderr.String()))
	}
	if readErr != nil {
		return nil, fmt.Errorf("%w: 读取 ffmpeg 输出失败: %v", ErrDecode, readErr)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: 解码结果为空（%s）", ErrDecode, tail(stderr.String()))
	}
	if len(raw)%4 != 0 {
		return nil, fmt.Errorf("%w: PCM 长度不是 4 的倍数（%d 字节）", ErrDecode, len(raw))
	}

	n := int64(len(raw) / 4)
	if n > maxSamples {
		return nil, fmt.Errorf("%w: 超过 STT_MAX_DURATION=%s", ErrTooLong, d.MaxDuration)
	}

	samples := make([]float32, n)
	for i := int64(0); i < n; i++ {
		samples[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return &Audio{Samples: samples, SampleRate: TargetRate}, nil
}

// IsSilk 判断文件头是否为微信/QQ 的 silk 流（"#!SILK_V3"，可能带 0x02 前缀）。
func IsSilk(head []byte) bool {
	const magic = "#!SILK_V3"
	if len(head) >= len(magic) && string(head[:len(magic)]) == magic {
		return true
	}
	if len(head) >= len(magic)+1 && head[0] == 0x02 && string(head[1:len(magic)+1]) == magic {
		return true
	}
	return false
}

func isSilkFile(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("%w: %s", ErrInputNotFound, path)
	}
	defer f.Close()

	head := make([]byte, 16)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("%w: 读取文件头失败: %v", ErrDecode, err)
	}
	return IsSilk(head[:n]), nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	const max = 400
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}
