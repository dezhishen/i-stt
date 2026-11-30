package audio

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestIsSilk(t *testing.T) {
	cases := []struct {
		name string
		head []byte
		want bool
	}{
		{"silk v3", []byte("#!SILK_V3\x00\x00"), true},
		{"silk v3 with 0x02", []byte{0x02, '#', '!', 'S', 'I', 'L', 'K', '_', 'V', '3'}, true},
		{"wav", []byte("RIFF\x00\x00\x00\x00WAVE"), false},
		{"short", []byte("#!SI"), false},
		{"empty", nil, false},
	}
	for _, c := range cases {
		if got := IsSilk(c.head); got != c.want {
			t.Errorf("%s: IsSilk()=%v, 期望 %v", c.name, got, c.want)
		}
	}
}

func TestDecodeRejectsRelativePath(t *testing.T) {
	d := New("ffmpeg", "", 24000, time.Minute)
	_, err := d.Decode(context.Background(), "relative/foo.wav")
	if !errors.Is(err, ErrInputNotFound) {
		t.Fatalf("期望 ErrInputNotFound，得到 %v", err)
	}
}

func TestDecodeMissingFile(t *testing.T) {
	d := New("ffmpeg", "", 24000, time.Minute)
	_, err := d.Decode(context.Background(), filepath.Join(t.TempDir(), "nope.wav"))
	if !errors.Is(err, ErrInputNotFound) {
		t.Fatalf("期望 ErrInputNotFound，得到 %v", err)
	}
}

func TestDecodeSilkWithoutDecoderFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.silk")
	if err := os.WriteFile(path, []byte("#!SILK_V3\x00\x01\x02"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := New("ffmpeg", "", 24000, time.Minute)
	_, err := d.Decode(context.Background(), path)
	if !errors.Is(err, ErrDecode) {
		t.Fatalf("期望 ErrDecode，得到 %v", err)
	}
}

func TestDecodeWav(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("未安装 ffmpeg")
	}
	wav := makeSine(t, 1.7)
	d := New("ffmpeg", "", 24000, time.Minute)

	a, err := d.Decode(context.Background(), wav)
	if err != nil {
		t.Fatal(err)
	}
	if a.SampleRate != TargetRate {
		t.Fatalf("采样率 = %d，期望 %d", a.SampleRate, TargetRate)
	}
	if got := a.Duration(); math.Abs(got-1.7) > 0.1 {
		t.Fatalf("时长 = %.2fs，期望 ≈1.7s", got)
	}
	for _, s := range a.Samples {
		if s < -1.5 || s > 1.5 {
			t.Fatalf("样本越界: %v", s)
		}
	}
}

func TestDecodeTooLong(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("未安装 ffmpeg")
	}
	wav := makeSine(t, 5)
	d := New("ffmpeg", "", 24000, 2*time.Second)
	_, err := d.Decode(context.Background(), wav)
	if !errors.Is(err, ErrTooLong) {
		t.Fatalf("期望 ErrTooLong，得到 %v", err)
	}
}

func TestCheckRequiresFFmpeg(t *testing.T) {
	d := New("definitely-not-ffmpeg", "", 24000, time.Minute)
	if _, err := d.Check(); err == nil {
		t.Fatal("ffmpeg 缺失时应返回错误")
	}
}

func makeSine(t *testing.T, seconds float64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sine.wav")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440",
		"-t", strconv.FormatFloat(seconds, 'f', 3, 64),
		"-ar", "16000", "-ac", "1", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试音频失败: %v: %s", err, out)
	}
	return path
}
