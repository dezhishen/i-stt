package asr

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeUTF8(t *testing.T) {
	full := "关闭主卧的空调"

	t.Run("合法字符串不动", func(t *testing.T) {
		if got := SanitizeUTF8(full); got != full {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("尾部半个三字节字符", func(t *testing.T) {
		// "调" 的 UTF-8 是 e8 b0 83，这里只留前两个字节
		broken := full[:len(full)-1]
		got := SanitizeUTF8(broken)
		if got != "关闭主卧的空" {
			t.Fatalf("got %q，期望 %q", got, "关闭主卧的空")
		}
		if !utf8.ValidString(got) {
			t.Fatal("结果必须是合法 UTF-8")
		}
	})

	t.Run("尾部只有续字节", func(t *testing.T) {
		broken := "你好" + string([]byte{0xe5, 0xbd})
		if got := SanitizeUTF8(broken); got != "你好" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("中间有非法字节", func(t *testing.T) {
		got := SanitizeUTF8("你好" + string([]byte{0xff}) + "世界")
		if strings.ContainsRune(got, '\uFFFD') || !utf8.ValidString(got) {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("全非法", func(t *testing.T) {
		got := SanitizeUTF8(string([]byte{0xff, 0xfe}))
		if got != "" {
			t.Fatalf("got %q，期望空", got)
		}
	})
}
