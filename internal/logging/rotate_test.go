package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, w *RotatingFileWriter, s string) {
	t.Helper()
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func backups(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".log.") {
			out = append(out, e.Name())
		}
	}
	return out
}

// 超过大小上限时滚动，且新内容落在新文件里。
func TestRotateBySize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stt.log")

	w, err := NewRotatingFileWriter(path, 20, 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	write(t, w, "0123456789")
	write(t, w, "0123456789") // 恰好 20 字节
	write(t, w, "abcdef")     // 触发滚动

	if got := backups(t, dir); len(got) != 1 {
		t.Fatalf("期望 1 个备份，得到 %v", got)
	}

	cur, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(cur) != "abcdef" {
		t.Fatalf("当前文件 = %q，期望滚动后的新内容", cur)
	}
}

// 备份数量超过上限时，最老的被清理。
func TestRotateKeepsMaxBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stt.log")

	w, err := NewRotatingFileWriter(path, 5, 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	for i := 0; i < 6; i++ {
		write(t, w, "abcdef")
		// 让每个备份的 mtime 有区分度，保证排序稳定
		time.Sleep(2 * time.Millisecond)
	}

	if got := backups(t, dir); len(got) > 2 {
		t.Fatalf("期望最多保留 2 份备份，得到 %d: %v", len(got), got)
	}
}

// 超过保留期的备份会被删掉。
func TestCleanupByAge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stt.log")

	old := path + ".20200101T000000.000"
	if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}

	w, err := NewRotatingFileWriter(path, 1<<20, 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("超期备份应被清理: %v", err)
	}
}

// 追加写入不丢历史内容。
func TestAppendExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stt.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	w, err := NewRotatingFileWriter(path, 1<<20, 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	write(t, w, "new\n")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "old\nnew\n" {
		t.Fatalf("内容 = %q", data)
	}
}

func TestReopenAfterClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stt.log")

	w, err := NewRotatingFileWriter(path, 1<<20, 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close 应幂等: %v", err)
	}
	write(t, w, "again")
	w.Close()

	data, _ := os.ReadFile(path)
	if string(data) != "again" {
		t.Fatalf("内容 = %q", data)
	}
}
