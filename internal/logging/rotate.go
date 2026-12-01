// Package logging 提供按大小滚动、按份数与保留期清理的日志文件写入器。
//
// 零第三方依赖：只用标准库实现。设计目标很朴素——
//   - 日志要落盘，但不允许无限增长
//   - 旋转移位是原子 rename，不会让读者看到半截文件
//   - 与 stdout 同时写（docker logs 仍然可用）
package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultMaxAge 是备份文件的默认保留期。
const DefaultMaxAge = 7 * 24 * time.Hour

// RotatingFileWriter 是按大小滚动的日志文件写入器，并发安全。
//
// 文件布局（path = /data/logs/stt.log）：
//
//	stt.log                      当前文件
//	stt.log.20261201T120000.000  历史文件（滚动时按时间戳改名）
type RotatingFileWriter struct {
	path       string
	maxSize    int64
	maxBackups int
	maxAge     time.Duration

	mu   sync.Mutex
	f    *os.File
	size int64
}

// NewRotatingFileWriter 打开（或创建）日志文件。
//
// maxSize 为单文件字节上限；maxBackups 为保留的历史文件个数；maxAge 为历史文件最长保留时间。
// maxBackups<=0 时默认保留 5 份，maxAge<=0 时默认 7 天。
func NewRotatingFileWriter(path string, maxSize int64, maxBackups int, maxAge time.Duration) (*RotatingFileWriter, error) {
	if path == "" {
		return nil, fmt.Errorf("logging: 日志路径不能为空")
	}
	if maxSize <= 0 {
		maxSize = 10 << 20
	}
	if maxBackups <= 0 {
		maxBackups = 5
	}
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("logging: 无法创建日志目录: %w", err)
	}

	w := &RotatingFileWriter{
		path:       path,
		maxSize:    maxSize,
		maxBackups: maxBackups,
		maxAge:     maxAge,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	w.cleanupLocked()
	return w, nil
}

// Write 实现 io.Writer。写入前检查容量，必要时先滚动。
func (w *RotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.f == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	// 当前文件已有内容且再加就超限 → 先滚动（单条超大日志仍会完整写入新文件）
	if w.size > 0 && w.size+int64(len(p)) > w.maxSize {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}

	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 关闭当前文件，可重复调用。
func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// Path 返回当前日志文件路径。
func (w *RotatingFileWriter) Path() string { return w.path }

func (w *RotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("logging: 无法打开日志文件 %s: %w", w.path, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("logging: 无法读取日志文件状态: %w", err)
	}
	w.f = f
	w.size = st.Size()
	return nil
}

// rotateLocked 把当前文件改名归档，然后重新打开一个新文件。
func (w *RotatingFileWriter) rotateLocked() error {
	if w.f != nil {
		if err := w.f.Close(); err != nil {
			return err
		}
		w.f = nil
	}

	backup := fmt.Sprintf("%s.%s", w.path, time.Now().Format("20060102T150405.000"))
	if err := os.Rename(w.path, backup); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("logging: 归档日志失败: %w", err)
	}
	if err := w.openLocked(); err != nil {
		return err
	}
	w.cleanupLocked()
	return nil
}

// cleanupLocked 删除超期或超量的历史文件。
func (w *RotatingFileWriter) cleanupLocked() {
	backups := w.listBackupsLocked()
	if len(backups) == 0 {
		return
	}

	deadline := time.Now().Add(-w.maxAge)
	for _, b := range backups {
		if b.modTime.Before(deadline) {
			_ = os.Remove(b.path)
		}
	}

	// 重新列一次，按时间从新到旧，只保留最新的 maxBackups 份
	backups = w.listBackupsLocked()
	for i, b := range backups {
		if i < w.maxBackups {
			continue
		}
		_ = os.Remove(b.path)
	}
}

type backupFile struct {
	path    string
	modTime time.Time
}

// listBackupsLocked 返回历史文件（按修改时间从新到旧）。
func (w *RotatingFileWriter) listBackupsLocked() []backupFile {
	dir := filepath.Dir(w.path)
	prefix := filepath.Base(w.path) + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]backupFile, 0, len(entries))
	for _, en := range entries {
		if en.IsDir() || !strings.HasPrefix(en.Name(), prefix) {
			continue
		}
		info, err := en.Info()
		if err != nil {
			continue
		}
		out = append(out, backupFile{path: filepath.Join(dir, en.Name()), modTime: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].modTime.After(out[j].modTime) })
	return out
}
