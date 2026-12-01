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
