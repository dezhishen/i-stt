package asr

import "testing"

func TestTrimSilence(t *testing.T) {
	const sr = 16000
	speech := func(n int, amp float32) []float32 {
		s := make([]float32, n)
		for i := range s {
			// 交替正负，保证不是直流
			if i%2 == 0 {
				s[i] = amp
			} else {
				s[i] = -amp
			}
		}
		return s
	}

	t.Run("裁掉首尾静音", func(t *testing.T) {
		var x []float32
		x = append(x, make([]float32, 400*sr/1000)...) // 400ms 静音
		x = append(x, speech(1000*sr/1000, 0.3)...)    // 1s 语音
		x = append(x, make([]float32, 300*sr/1000)...) // 300ms 静音
		got := TrimSilence(x)
		// 语音 1s + 两端各 100ms padding
		if d := float64(len(got)) / sr; d < 1.1 || d > 1.3 {
			t.Fatalf("裁切后时长 %.2fs，期望约 1.2s", d)
		}
	})

	t.Run("没有静音就原样返回", func(t *testing.T) {
		x := speech(sr, 0.3)
		if got := TrimSilence(x); len(got) != len(x) {
			t.Fatalf("长度变了: %d -> %d", len(x), len(got))
		}
	})

	t.Run("太短不动", func(t *testing.T) {
		x := speech(keepAtLeast-1, 0.3)
		if got := TrimSilence(x); len(got) != len(x) {
			t.Fatal("短音频不应该被裁")
		}
	})

	t.Run("整段静音原样返回", func(t *testing.T) {
		x := make([]float32, sr)
		if got := TrimSilence(x); len(got) != len(x) {
			t.Fatal("全静音不应该裁成 0")
		}
	})
}

func TestStats(t *testing.T) {
	x := make([]float32, 16000)
	for i := 4000; i < 12000; i++ { // 中间 50% 有声音
		x[i] = 0.5
	}
	st := Stats(x, 16000)
	if st.Samples != 16000 || st.Duration != 1 {
		t.Fatalf("基础字段不对: %+v", st)
	}
	if st.Peak < 0.49 {
		t.Fatalf("peak = %v", st.Peak)
	}
	if st.Ratio < 0.45 || st.Ratio > 0.55 {
		t.Fatalf("speech ratio = %v，期望约 0.5", st.Ratio)
	}
}

func TestRepeatToMin(t *testing.T) {
	const sr = 16000
	short := make([]float32, sr/2) // 0.5s
	for i := range short {
		short[i] = 0.2
	}

	t.Run("太短就重复到目标时长", func(t *testing.T) {
		got, copies := RepeatToMin(short, 1.2, sr, 3)
		if copies != 3 { // ceil(1.2/0.5)=3
			t.Fatalf("copies = %d，期望 3", copies)
		}
		if d := float64(len(got)) / sr; d < 1.2 {
			t.Fatalf("拼接后 %.2fs，期望 ≥1.2s", d)
		}
	})

	t.Run("够长就不动", func(t *testing.T) {
		long := make([]float32, 2*sr)
		got, copies := RepeatToMin(long, 1.2, sr, 3)
		if copies != 1 || len(got) != len(long) {
			t.Fatalf("不该重复: copies=%d len=%d", copies, len(got))
		}
	})

	t.Run("关闭时不重复", func(t *testing.T) {
		if _, copies := RepeatToMin(short, 0, sr, 3); copies != 1 {
			t.Fatal("minDur=0 时不该重复")
		}
	})

	t.Run("份数有上限", func(t *testing.T) {
		tiny := make([]float32, sr/20) // 0.05s，理论上需要 24 份
		got, copies := RepeatToMin(tiny, 1.2, sr, 3)
		if copies != 3 {
			t.Fatalf("copies = %d，期望被限制到 3", copies)
		}
		if len(got) == 0 {
			t.Fatal("结果不应为空")
		}
	})
}

func TestPadTo(t *testing.T) {
	const sr = 16000
	short := make([]float32, sr/2) // 0.5s

	got, padded := PadTo(short, 1.0, sr)
	if !padded {
		t.Fatal("0.5s 应该被补到 1s")
	}
	if len(got) != sr {
		t.Fatalf("补后长度 %d，期望 %d", len(got), sr)
	}
	if got[0] != short[0] || got[len(short)] != 0 {
		t.Fatal("补的内容必须是尾部静音，不能动原样本")
	}

	long := make([]float32, 2*sr)
	if got, padded := PadTo(long, 1.0, sr); padded || len(got) != len(long) {
		t.Fatal("够长就不该补")
	}

	if _, padded := PadTo(short, 0, sr); padded {
		t.Fatal("minDur=0 时不该补")
	}
}

// 0.3s 的语音重复到 1.2s：这正是日志里 copies=3 只到 0.94s 的场景。
func TestRepeatToMinCoversOneSecond(t *testing.T) {
	const sr = 16000
	short := make([]float32, sr*3/10) // 0.3s
	got, copies := RepeatToMin(short, 1.2, sr, 8)
	if copies != 4 {
		t.Fatalf("copies = %d，期望 4（0.3s×4≥1.2s）", copies)
	}
	if d := float64(len(got)) / sr; d < 1.2 {
		t.Fatalf("拼接后 %.2fs，期望 ≥1.2s（否则 whisper 只看到 99 帧 mel）", d)
	}
}
