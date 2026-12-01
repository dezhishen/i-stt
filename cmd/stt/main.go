// Command stt 是本地语音转写服务的入口（DESIGN.md）。
//
// 启动顺序刻意做成"先校验、后加载"：任何基础设施缺失都在启动阶段显式失败，
// 保证 GET /health 返回 ok=true 时服务确实可用（需求 R3、验收 A2）。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dezhishen/i-stt/internal/api"
	"github.com/dezhishen/i-stt/internal/asr/whispercpp"
	"github.com/dezhishen/i-stt/internal/audio"
	"github.com/dezhishen/i-stt/internal/config"
	"github.com/dezhishen/i-stt/internal/dict"
	"github.com/dezhishen/i-stt/internal/instance"
	"github.com/dezhishen/i-stt/internal/logging"
	"github.com/dezhishen/i-stt/internal/model"
)

// 构建信息由 -ldflags "-X main.version=... -X main.commit=... -X main.built=..." 注入。
var (
	version = "dev"
	commit  = "none"
	built   = "unknown"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "stt: %v\n", err)
		os.Exit(1)
	}
}

func run() (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// 日志：同时写 stdout（docker logs 可用）与滚动文件（落盘 + 自动清理）
	writer := io.Writer(os.Stdout)
	logFile := ""
	if !logDisabled(cfg.LogFile) {
		rw, ferr := logging.NewRotatingFileWriter(cfg.LogFile, cfg.LogMaxSize, cfg.LogMaxBackup, cfg.LogMaxAge)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "stt: 日志文件不可用，仅写 stdout: %v\n", ferr)
		} else {
			defer rw.Close()
			writer = io.MultiWriter(os.Stdout, rw)
			logFile = rw.Path()
		}
	}
	log := newLogger(writer, cfg.LogLevel)
	slog.SetDefault(log)
	defer func() {
		if err != nil {
			log.Error("服务异常退出", "err", err)
		}
	}()

	log.Info("启动 stt 服务", "version", version, "commit", commit, "built", built,
		"device", cfg.Device, "bind", cfg.DialAddress(), "threads", cfg.Threads,
		"data_dir", cfg.DataDir, "log_file", logFile)

	// 1) 单实例锁：必须在加载模型之前拿到
	release, err := instance.Acquire(cfg.LockPath)
	if err != nil {
		return err
	}
	defer release()

	// 2) 模型文件：缺失或损坏时按需自动下载（DESIGN.md §7.3）
	modelPath, err := ensureModel(cfg, log)
	if err != nil {
		return err
	}
	log.Info("模型已定位", "model", modelPath)

	// 3) 外部解码工具
	decoder := audio.New(cfg.FFmpeg, cfg.SilkDecoder, cfg.SilkRate, cfg.MaxDuration)
	warnings, err := decoder.Check()
	if err != nil {
		return err
	}
	for _, w := range warnings {
		log.Warn(w)
	}

	// 4) 词典（缺失/损坏都不阻断启动）
	engine := dict.New(dict.Options{
		Dir:        cfg.DictDir(),
		LegacyPath: cfg.LegacyDictPath(),
		Capacity:   cfg.DictCache,
		Log:        log,
	})
	log.Info("词典就绪", "dir", engine.Dir(), "groups", engine.Names(), "cache", engine.Stats())

	// 5) 推理后端：设备不满足要求就失败，绝不静默回退 CPU
	device, err := config.ParseDevice(cfg.Device)
	if err != nil {
		return err
	}
	devices := whispercpp.Devices()
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, d.String())
	}
	log.Info("可见计算设备", "devices", names)

	backend, err := whispercpp.New(whispercpp.Config{
		ModelPath:        modelPath,
		DeviceLabel:      device.Raw,
		UseGPU:           device.IsGPU(),
		GPUIndex:         device.Index,
		Threads:          cfg.Threads,
		AudioCtx:         cfg.AudioCtx,
		Log:              log,
		Debug:            strings.EqualFold(cfg.LogLevel, "debug"),
		TemperatureInc:   cfg.TemperatureInc,
		BestOf:           cfg.BestOf,
		RetryTemperature: cfg.RetryTemperature,
		NoSpeechThold:    cfg.NoSpeechThold,
		MinSpeechSeconds: cfg.MinSpeechSeconds,
		MinVoicedSeconds: cfg.MinVoicedSeconds,
	})
	if err != nil {
		return err
	}
	defer backend.Close()

	info := backend.Info()
	if !device.IsGPU() {
		log.Warn("按配置以 CPU 推理：Transcribe 会明显变慢（DESIGN.md 非目标，仅用于无核显机器）")
	}
	log.Info("推理后端就绪", "backend", info.Backend, "device", info.Device, "model", info.Model)
	if si := whispercpp.SystemInfo(); si != "" {
		log.Info("whisper.cpp 自检", "info", strings.ReplaceAll(si, "\n", " | "))
	}

	// 6) HTTP
	handler := api.New(api.Options{
		Dict:          engine,
		ASR:           backend,
		Decoder:       decoder,
		BasePrompt:    cfg.Prompt,
		Version:       version,
		Commit:        commit,
		Built:         built,
		DefaultGroups: cfg.DefaultGroups,
		MaxUpload:     cfg.MaxUpload,
		Log:           log,
	}).Handler()

	srv := &http.Server{
		Addr:              cfg.DialAddress(),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：转写耗时取决于音频长度与首次编译
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("HTTP 监听中", "url", cfg.BaseURL(), "health", cfg.BaseURL()+"/health")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-errCh:
		return fmt.Errorf("HTTP 服务异常退出: %w", err)
	case <-ctx.Done():
		log.Info("收到退出信号，开始优雅关闭")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("优雅关闭失败: %w", err)
	}
	log.Info("已退出")
	return nil
}

// modelDownloadTimeout 是单次自动下载的总时限。模型几百 MB，给宽一点。
const modelDownloadTimeout = 30 * time.Minute

// ensureModel 定位模型文件；默认位置缺失或损坏时按 STT_MODEL_AUTO_DOWNLOAD 下载。
//
// 只有"默认位置"才自动下载：STT_MODEL_DIR 是用户显式指定的路径，
// 猜错了就是猜错了，不如直接报错让他改配置。
func ensureModel(cfg *config.Config, log *slog.Logger) (string, error) {
	if cfg.ModelDir == "" && cfg.ModelAutoDownload {
		target := filepath.Join(cfg.ModelsDir(), cfg.Model)
		ctx, cancel := context.WithTimeout(context.Background(), modelDownloadTimeout)
		defer cancel()

		res, err := model.Ensure(ctx, model.Spec{
			Path:   target,
			URL:    cfg.ModelDownloadURL(cfg.Model),
			SHA256: cfg.ModelSHA256,
			Log:    log,
		})
		if err != nil {
			return "", fmt.Errorf("模型自动下载失败（可用 STT_MODEL_URL 指定镜像，或手动放到 %s，或 STT_MODEL_AUTO_DOWNLOAD=0 关掉自动下载）: %w",
				target, err)
		}
		if res.Downloaded {
			log.Info("模型下载完成", "model", res.Path,
				"size", model.HumanBytes(res.Bytes),
				"took", res.Took.Round(time.Second).String(),
				"from", res.Source)
		}
	}
	return cfg.ResolveModelPath()
}

func newLogger(w io.Writer, level string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lv}))
}

// logDisabled 支持把 STT_LOG_FILE 设成 off/none/- 来只写 stdout。
func logDisabled(path string) bool {
	switch strings.ToLower(strings.TrimSpace(path)) {
	case "", "off", "none", "-", "stdout":
		return true
	}
	return false
}
