// Command mineru-api starts the MinerU-compatible V1 document parsing HTTP service.
//
// Assembly chain: config → infer backend (mock|yzma) → pdf WASM renderer →
// pipeline.Service → api.Server (/v1) → http.Server (graceful shutdown).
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
	configPath := flag.String("config", "", "path to YAML config file (MU_CONFIG env var also works)")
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

	// File/job janitor: cleans up expired records and unreferenced blobs by retention period.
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
		// The wait limit for synchronous /file_parse is controlled by api.*_wait_timeout,
		// so no fixed WriteTimeout is set (0 = decided by the handling logic).
		WriteTimeout: 0,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// Inference health watchdog: after Health errors 3 times in a row (backend failing continuously with no success for 5 minutes),
	// exit proactively so the deploy script's supervisor restarts the process. A plain 503 does not self-heal.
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
	// Shutdown order: HTTP stops accepting → stop janitor → cancel all active jobs and wait →
	// (defer chain) backend.Close/pdfRenderer.Close unload shared libraries.
	// Reversing the order would unload the dylib while purego FFI calls are in flight, causing a segfault.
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
