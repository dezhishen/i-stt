package asr

import (
	"strings"
	"testing"
)

func TestBuildPromptWithoutVocab(t *testing.T) {
	p, dropped := BuildPrompt("以下是普通话的句子。", nil)
	if p != "以下是普通话的句子。" {
		t.Fatalf("无词表时应原样返回基础提示词，得到 %q", p)
	}
	if dropped != 0 {
		t.Fatalf("dropped = %d，期望 0", dropped)
	}
}

func TestBuildPromptJoinsVocab(t *testing.T) {
	p, dropped := BuildPrompt("以下是普通话的句子。", []string{"主卧", "除湿", "  ", "小南瓜"})
	if dropped != 0 {
		t.Fatalf("dropped = %d，期望 0", dropped)
	}
	if !strings.Contains(p, "主卧、除湿、小南瓜") {
		t.Fatalf("词表未按预期拼接: %q", p)
	}
	if !strings.HasSuffix(p, "。") {
		t.Fatalf("提示词应以句号结尾: %q", p)
	}
}

func TestBuildPromptTruncatesToBudget(t *testing.T) {
	vocab := make([]string, 0, 80)
	for i := 0; i < 80; i++ {
		vocab = append(vocab, strings.Repeat("词", 5))
	}
	p, dropped := BuildPrompt("以下是普通话的句子。", vocab)
	if got := PromptRunes(p); got > MaxPromptRunes {
		t.Fatalf("提示词 %d rune，超过预算 %d", got, MaxPromptRunes)
	}
	if dropped == 0 {
		t.Fatal("词表明显超预算时应丢弃部分词")
	}
}

func TestBuildPromptTruncatesOversizedBase(t *testing.T) {
	base := strings.Repeat("基", MaxPromptRunes+50)
	p, _ := BuildPrompt(base, []string{"词"})
	if got := PromptRunes(p); got > MaxPromptRunes {
		t.Fatalf("提示词 %d rune，超过预算 %d", got, MaxPromptRunes)
	}
}

func TestBuildPromptEmptyBaseUsesDefault(t *testing.T) {
	p, _ := BuildPrompt("   ", nil)
	if p == "" {
		t.Fatal("空基础提示词应回落到内置默认值")
	}
}
