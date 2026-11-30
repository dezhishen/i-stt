package main

import "testing"

func TestParseSemver(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want string
	}{
		{"v1.2.3", true, "v1.2.3"},
		{"1.2.3", true, "v1.2.3"},
		{"v1.2", true, "v1.2.0"},
		{"v2", true, "v2.0.0"},
		{"v1.2.3-rc1", true, "v1.2.3-rc1"},
		{"v1.2.3+build.7", true, "v1.2.3"},
		{"dev", false, ""},
		{"(devel)", false, ""},
		{"", false, ""},
		{"v1.2.3.4", false, ""},
		{"v1.x.3", false, ""},
	}
	for _, c := range cases {
		got, ok := parseSemver(c.in)
		if ok != c.ok {
			t.Errorf("parseSemver(%q) ok=%v，期望 %v", c.in, ok, c.ok)
			continue
		}
		if ok && got.String() != c.want {
			t.Errorf("parseSemver(%q) = %q，期望 %q", c.in, got.String(), c.want)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.0.0", "v1.0.0", 0},
		{"v1.0.0", "v1.0.1", -1},
		{"v1.2.0", "v1.1.9", 1},
		{"v2.0.0", "v1.99.99", 1},
		{"v1.0.0-rc1", "v1.0.0", -1},
		{"v1.0.0", "v1.0.0-rc1", 1},
		{"v1.0.0-alpha", "v1.0.0-beta", -1},
	}
	for _, c := range cases {
		a, _ := parseSemver(c.a)
		b, _ := parseSemver(c.b)
		if got := a.compare(b); got != c.want {
			t.Errorf("compare(%s, %s) = %d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestIsNewer(t *testing.T) {
	if !isNewer("v1.0.0", "v1.0.1") {
		t.Fatal("v1.0.1 应比 v1.0.0 新")
	}
	if isNewer("v1.0.1", "v1.0.1") {
		t.Fatal("相同版本不应判定为新")
	}
	if isNewer("dev", "v1.0.0") {
		t.Fatal("无法解析的当前版本不应判定为新")
	}
}

func TestAssetName(t *testing.T) {
	if got := assetName("linux", "amd64"); got != "sttctl-linux-amd64" {
		t.Fatalf("assetName(linux, amd64) = %q", got)
	}
	if got := assetName("windows", "arm64"); got != "sttctl-windows-arm64.exe" {
		t.Fatalf("assetName(windows, arm64) = %q", got)
	}
}

func TestSplitCSVAndStringList(t *testing.T) {
	got := splitCSV(" home , work ,, ")
	if len(got) != 2 || got[0] != "home" || got[1] != "work" {
		t.Fatalf("splitCSV = %v", got)
	}

	var l stringList
	_ = l.Set("home,work")
	_ = l.Set(" car ")
	if len(l) != 3 || l[2] != "car" {
		t.Fatalf("stringList = %v", l)
	}
}

func TestRunUnknownCommand(t *testing.T) {
	code, err := run([]string{"nope"})
	if err == nil || code != 2 {
		t.Fatalf("未知命令应返回 2 + error，得到 code=%d err=%v", code, err)
	}
}

func TestRunHelp(t *testing.T) {
	if code, err := run([]string{"help"}); err != nil || code != 0 {
		t.Fatalf("help 应返回 0，得到 code=%d err=%v", code, err)
	}
}
