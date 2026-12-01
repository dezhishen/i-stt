package whispercpp

import "testing"

func TestLooksLooped(t *testing.T) {
	loop := ""
	for i := 0; i < 20; i++ {
		loop += "关闭主握的空谷"
	}
	cases := []struct {
		name string
		text string
		dur  float64
		want bool
	}{
		{"正常短句", "关闭主卧的空调", 1.7, false},
		{"正常长句", "帮我查一下明天上午十点的会议室预订情况", 4.0, false},
		{"空", "", 1.7, false},
		{"铺满20次", loop, 1.7, true},
		{"语速异常", "这是一段非常长的文本用来触发语速上限判定", 1.0, true},
		{"真实重复两遍", "好的好的", 2.0, false}, // 只重复 2 次不算循环
		{"重复三遍", "测试测试测试", 3.0, true},
		{"块不平铺", "关闭主卧的空调然后打开窗户", 3.0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := LooksLooped(c.text, c.dur); got != c.want {
				t.Fatalf("LooksLooped(%q, %.1f) = %v, want %v", c.text, c.dur, got, c.want)
			}
		})
	}
}

func TestLooksLoopedUnknownDuration(t *testing.T) {
	// 时长未知时只看平铺特征，不能因为除零/未知而误判
	if LooksLooped("关闭主卧的空调", 0) {
		t.Fatal("时长未知时正常文本不应被判为循环")
	}
	if !LooksLooped("测试测试测试", 0) {
		t.Fatal("平铺特征与时长无关")
	}
}

func TestCollapseRepeats(t *testing.T) {
	loop := ""
	for i := 0; i < 20; i++ {
		loop += "关闭主握的空谷"
	}
	cases := []struct {
		name    string
		in      string
		want    string
		changed bool
	}{
		{"铺满20次", loop, "关闭主握的空谷", true},
		{"带尾部标点", loop + "。", "关闭主握的空谷", true},
		{"正常文本不动", "关闭主卧的空调", "关闭主卧的空调", false},
		{"重复两次不动", "好的好的", "好的好的", false},
		{"重复三次算循环", "测试测试测试", "测试", true},
		{"块不平铺不动", "关闭主卧的空调然后开窗", "关闭主卧的空调然后开窗", false},
		// whisper 循环常停在 18.5 遍：最后一截是半块，也要能折叠
		{"尾半块也折叠", loop + "关闭主握", "关闭主握的空谷", true},
		{"空格分词也折叠", "你好啊, 你好啊, 你好啊, 你好啊, ", "你好啊, ", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, changed := CollapseRepeats(c.in)
			if got != c.want || changed != c.changed {
				t.Fatalf("CollapseRepeats(%q) = (%q, %v)，期望 (%q, %v)",
					c.in, got, changed, c.want, c.changed)
			}
		})
	}
}

func TestCollapseNearRepeats(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		changed bool
	}{
		// 用户实测：不同副本被转录成长度不一、标点不同的块
		{"长度不一致", "你好啊!你好!你好!你好", "你好啊!", true},
		{"标点不一致", "你好啊！你好。你好，你好", "你好啊！", true},
		// U+FE51（﹑）这种兼容标点也要能吃掉
		{"兼容标点", "你好﹑你好﹑你好﹑你好", "你好﹑", true},
		{"正常句子不动", "关闭主卧的空调，然后打开窗户。", "关闭主卧的空调，然后打开窗户。", false},
		{"只有两块不动", "你好!你好!", "你好!你好!", false},
		{"不同内容不动", "打开空调。关掉加湿器。拉开窗帘。", "打开空调。关掉加湿器。拉开窗帘。", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, changed := CollapseNearRepeats(c.in)
			if got != c.want || changed != c.changed {
				t.Fatalf("CollapseNearRepeats(%q) = (%q, %v)，期望 (%q, %v)",
					c.in, got, changed, c.want, c.changed)
			}
		})
	}
}
