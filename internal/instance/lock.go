//go:build unix

// Package instance 提供单实例文件锁（DESIGN.md §6 STT_LOCK）。
//
// 目的是防止两个进程同时持有同一块 GPU / 同一份模型上下文：
// 拿到锁之后才加载模型，第二个进程会立刻失败而不是把显存打爆。
package instance

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Acquire 以非阻塞方式获取独占锁。返回的 release 必须被调用（通常 defer）。
func Acquire(path string) (release func(), err error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("instance: 无法创建锁目录 %s: %w", dir, err)
		}
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("instance: 无法打开锁文件 %s: %w", path, err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("instance: %s 已被另一个实例占用: %w", path, err)
	}

	// 记录 pid，方便排查。
	_ = f.Truncate(0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())

	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
