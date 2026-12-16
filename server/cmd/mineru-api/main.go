// Command mineru-api 启动 MinerU 兼容的 V1 文档解析 HTTP 服务。
//
// 组装链：config → infer 后端（mock|yzma）→ pdf WASM 渲染器 →
// pipeline.Service → api.Server（/v1）→ http.Server（优雅停机）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"mineru/server/internal/adapters"
	"mineru/server/internal/api"
	"mineru/server/internal/config"
	"mineru/server/internal/infer"
	"mineru/server/internal/pdf"
	"mineru/server/internal/pipeline"
)

func main() {
	configPath := flag.String("config", "", "YAML 配置文件路径（也可用 MU_CONFIG 环境变量）")
	flag.Parse()

	if err := run(*configPath); err != nil {
		fmt.Fprintf(os.Stderr, "mineru-api: %v\n", err)
		os.Exit(1)
	}
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := newLogger(cfg.Log)
	slog.SetDefault(logger)

	backend, err := infer.New(cfg.Model.Backend, adapters.InferOptions(cfg))
	if err != nil {
		return fmt.Errorf("init inference backend %q: %w", cfg.Model.Backend, err)
	}
	defer backend.Close()

	pdfRenderer, err := pdf.NewRenderer(adapters.PDFOptions(cfg))
	if err != nil {
		return fmt.Errorf("init pdf renderer: %w", err)
	}
	defer pdfRenderer.Close()

	svc := pipeline.New(adapters.PipelineDeps(cfg, adapters.PDFRenderer{R: pdfRenderer}, backend, nil))
	apiSrv, err := api.New(api.Options{
		Pipeline:             svc,
		Probe:                backend.Health,
		Retention:            time.Duration(cfg.Server.FileRetentionHours) * time.Hour,
		MaxFileBytes:         int64(cfg.Server.MaxUploadMB) * 1024 * 1024,
		MaxFilesPerJob:       cfg.Server.MaxFilesPerJob,
		MaxConcurrentJobs:    cfg.Server.MaxConcurrentJobs,
		MaxQueuedJobs:        cfg.Server.MaxQueuedJobs,
		JobTimeout:           cfg.Server.JobTimeout,
		QueueTimeout:         cfg.Server.QueueTimeout,
		MaxInlineBytes:       int64(cfg.API.MaxInlineMB) * 1024 * 1024,
		MaxJSONBodyBytes:     int64(cfg.API.MaxJSONBodyMB) * 1024 * 1024,
		MaxPagesPerFile:      cfg.API.MaxPagesPerFile,
		DefaultWaitTimeout:   cfg.API.DefaultWaitTimeout,
		MaxWaitTimeout:       cfg.API.MaxWaitTimeout,
		LegacyWaitTimeout:    cfg.API.LegacyWaitTimeout,
		LegacyMaxPageID:      cfg.API.LegacyMaxPageID,
		LegacyBackend:        cfg.API.LegacyBackend,
		MaxFormFieldBytes:    cfg.API.MaxFormFieldBytes,
		UploadTTL:            cfg.API.UploadTTL,
		MaxUploadTTL:         cfg.API.MaxUploadTTL,
		URLFetchTimeout:      cfg.API.URLFetchTimeout,
		FileListDefaultLimit: cfg.API.FileListDefaultLimit,
		FileListMaxLimit:     cfg.API.FileListMaxLimit,
		JobListDefaultLimit:  cfg.API.JobListDefaultLimit,
		JobListMaxLimit:      cfg.API.JobListMaxLimit,
		ShutdownTimeout:      cfg.Server.ShutdownTimeout,
		AllowHTTPSource:      cfg.Server.AllowHTTPSource,
		AllowLocalSource:     cfg.Server.AllowLocalSource,
		Logger:               logger,
	})
	if err != nil {
		return fmt.Errorf("init api: %w", err)
	}

	// 文件/任务 janitor：按保留期清理过期记录与无引用 blob。
	janitorStop := make(chan struct{})
	janitorDone := make(chan struct{})
	go func() {
		defer close(janitorDone)
		ticker := time.NewTicker(cfg.Server.JanitorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if n := apiSrv.Cleanup(); n > 0 {
					slog.Info("api store cleanup", "removed", n)
				}
			case <-janitorStop:
				return
			}
		}
	}()

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           apiSrv,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		// 同步 /file_parse 的等待上限由 api.*_wait_timeout 控制，
		// 因此不设置固定的 WriteTimeout（0 = 由处理逻辑决定）。
		WriteTimeout: 0,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// 推理健康看门狗：Health 连续 3 次报错（后端连续失败且 5 分钟无成功）
	// 后主动退出，让 deploy 脚本的 supervisor 重新拉起进程。单纯 503 不会自愈。
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		bad := 0
		for {
			select {
			case <-janitorStop:
				return
			case <-ticker.C:
				if err := backend.Health(); err != nil {
					bad++
					slog.Warn("backend health check failed", "consecutive", bad, "error", err)
					if bad >= 3 {
						slog.Error("backend unhealthy; exiting for supervisor restart")
						os.Exit(1)
					}
				} else {
					bad = 0
				}
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("mineru-api listening",
			"addr", addr,
			"backend", cfg.Model.Backend,
			"model", cfg.Model.Path,
			"mmproj", cfg.Model.MMProj,
			"ngl", cfg.Model.NGL,
			"threads", cfg.Model.Threads,
			"max_concurrent_jobs", cfg.Server.MaxConcurrentJobs,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-stop:
		slog.Info("shutting down", "signal", sig.String())
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	// 停机顺序：HTTP 停止接收 → 停 janitor → 取消所有活动任务并等待 →
	// （defer 链）backend.Close/pdfRenderer.Close 卸载共享库。
	// 顺序颠倒会在 purego FFI 调用进行中卸载 dylib 导致段错误。
	close(janitorStop)
	<-janitorDone
	if err := apiSrv.Shutdown(shutCtx); err != nil {
		slog.Warn("api shutdown", "error", err)
	}
	return nil
}

func newLogger(cfg config.LogConfig) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(cfg.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if strings.ToLower(cfg.Format) == "json" {
		h = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		h = slog.NewTextHandler(os.Stdout, opts)
	}
	return slog.New(h)
}
