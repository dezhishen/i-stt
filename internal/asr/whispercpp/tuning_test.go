package whispercpp

import "testing"

func TestAudioCtxFor(t *testing.T) {
	const modelCtx = 1500
	cases := []struct {
		name    string
		samples int
		model   int
		want    int
	}{
		// 1.7s：27200 采样 → 170 帧 → ctx≈101
		{"1.7s", 27200, modelCtx, 101},
		// 4.03s：64480 采样 → 403 帧 → ctx≈230
		{"4s", 64480, modelCtx, 230},
		// 极短音频走下限
		{"0.1s", 1600, modelCtx, MinAudioCtx},
		{"空音频", 0, modelCtx, MinAudioCtx},
		// 30s 不超过模型上限
		{"30s", 480000, modelCtx, modelCtx},
		// 未知上限时不做裁剪
		{"未知上限", 27200, 0, 101},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AudioCtxFor(c.samples, c.model); got != c.want {
				t.Fatalf("AudioCtxFor(%d,%d) = %d, want %d", c.samples, c.model, got, c.want)
			}
		})
	}
}

// 不论多长，算出来的 ctx 都不能超过模型上限，也不能小于下限。
func TestAudioCtxForBounds(t *testing.T) {
	for _, samples := range []int{0, 1, 160, 16000, 27200, 300000, 1000000} {
		got := AudioCtxFor(samples, 1500)
		if got < MinAudioCtx || got > 1500 {
			t.Fatalf("samples=%d 得到越界的 ctx=%d", samples, got)
		}
	}
}
