package main

import (
	"strings"
	"testing"

	"github.com/dezhishen/i-stt/sdk/go/stt"
)

func TestHealthLine(t *testing.T) {
	full := healthLine(&stt.Health{
		OK: true, Device: "GPU", Version: "v0.0.4",
		Commit: "1216ec1", Built: "2026-12-01T06:00:00Z",
	})
	for _, want := range []string{"ok=true", "device=GPU", "version=v0.0.4", "commit=1216ec1", "built="} {
		if !strings.Contains(full, want) {
			t.Fatalf("healthLine 缺少 %q: %s", want, full)
		}
	}

	// 老服务端只回 version，不能打出 commit=none / built=unknown 这种噪音
	legacy := healthLine(&stt.Health{OK: true, Device: "GPU", Version: "docker", Commit: "none", Built: "unknown"})
	if strings.Contains(legacy, "commit=") || strings.Contains(legacy, "built=") {
		t.Fatalf("老服务端不应该打出 commit/built: %s", legacy)
	}
	if !strings.Contains(legacy, "version=docker") {
		t.Fatalf("version 应该原样显示: %s", legacy)
	}
}
