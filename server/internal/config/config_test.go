package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("Server.Port = %d, want 8080", cfg.Server.Port)
	}
	if cfg.Server.ReadTimeout != 10*time.Minute {
		t.Errorf("Server.ReadTimeout = %v, want 10m", cfg.Server.ReadTimeout)
	}
	if cfg.Server.MaxUploadMB != 200 {
		t.Errorf("Server.MaxUploadMB = %d, want 200", cfg.Server.MaxUploadMB)
	}
	if cfg.Server.MaxFilesPerJob != 100 {
		t.Errorf("Server.MaxFilesPerJob = %d, want 100", cfg.Server.MaxFilesPerJob)
	}
	if cfg.Server.MaxConcurrentJobs != 1 {
		t.Errorf("Server.MaxConcurrentJobs = %d, want 1", cfg.Server.MaxConcurrentJobs)
	}
	if cfg.Server.FileRetentionHours != 24 {
		t.Errorf("Server.FileRetentionHours = %d, want 24", cfg.Server.FileRetentionHours)
	}
	if cfg.Server.WaitMaxPages != 3 {
		t.Errorf("Server.WaitMaxPages = %d, want 3", cfg.Server.WaitMaxPages)
	}
	if cfg.Model.Backend != "mock" {
		t.Errorf("Model.Backend = %q, want mock", cfg.Model.Backend)
	}
	if cfg.Model.NGL != 0 {
		t.Errorf("Model.NGL = %d, want 0", cfg.Model.NGL)
	}
	if cfg.Model.Threads != 4 {
		t.Errorf("Model.Threads = %d, want 4", cfg.Model.Threads)
	}
	if cfg.Model.CtxSize != 16384 {
		t.Errorf("Model.CtxSize = %d, want 16384", cfg.Model.CtxSize)
	}
	if cfg.Model.MaxTokens != 8192 {
		t.Errorf("Model.MaxTokens = %d, want 8192", cfg.Model.MaxTokens)
	}
	if cfg.Model.Temp != 0.0 {
		t.Errorf("Model.Temp = %v, want 0.0", cfg.Model.Temp)
	}
	if cfg.Model.Slots != 4 {
		t.Errorf("Model.Slots = %d, want 4", cfg.Model.Slots)
	}
	if cfg.Model.UBatch != 2048 {
		t.Errorf("Model.UBatch = %d, want 2048", cfg.Model.UBatch)
	}
	if !cfg.Model.Rescue {
		t.Error("Model.Rescue = false, want true (rescue context is on by default)")
	}
	if cfg.Model.RescueCtx != 0 {
		t.Errorf("Model.RescueCtx = %d, want 0 (same as ctx_size)", cfg.Model.RescueCtx)
	}
	if cfg.Inference.Concurrency != 4 {
		t.Errorf("Inference.Concurrency = %d, want 4", cfg.Inference.Concurrency)
	}
	if cfg.Pipeline.PageConcurrency != 4 {
		t.Errorf("Pipeline.PageConcurrency = %d, want 4", cfg.Pipeline.PageConcurrency)
	}
	if cfg.Inference.PerPageTimeout != 300*time.Second {
		t.Errorf("Inference.PerPageTimeout = %v, want 300s", cfg.Inference.PerPageTimeout)
	}
	if cfg.Inference.MaxPixels != 1036*1036 {
		t.Errorf("Inference.MaxPixels = %d, want %d", cfg.Inference.MaxPixels, 1036*1036)
	}
	if cfg.Pipeline.RenderPrefetch != 2 {
		t.Errorf("Pipeline.RenderPrefetch = %d, want 2", cfg.Pipeline.RenderPrefetch)
	}
	if cfg.Pipeline.RunConcurrency != 2 {
		t.Errorf("Pipeline.RunConcurrency = %d, want 2", cfg.Pipeline.RunConcurrency)
	}
	if cfg.Log.Level != "info" {
		t.Errorf("Log.Level = %q, want info", cfg.Log.Level)
	}
	if cfg.Log.Format != "text" {
		t.Errorf("Log.Format = %q, want text", cfg.Log.Format)
	}
}

func TestLoadYAMLFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := `
server:
  port: 9090
model:
  backend: yzma
  path: /models/m.gguf
  mmproj: /models/mmproj.gguf
  ngl: 99
inference:
  concurrency: 2
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%q) error = %v", path, err)
	}
	if cfg.Server.Port != 9090 {
		t.Errorf("Server.Port = %d, want 9090", cfg.Server.Port)
	}
	if cfg.Model.Backend != "yzma" {
		t.Errorf("Model.Backend = %q, want yzma", cfg.Model.Backend)
	}
	if cfg.Model.Path != "/models/m.gguf" {
		t.Errorf("Model.Path = %q", cfg.Model.Path)
	}
	if cfg.Model.MMProj != "/models/mmproj.gguf" {
		t.Errorf("Model.MMProj = %q", cfg.Model.MMProj)
	}
	if cfg.Model.NGL != 99 {
		t.Errorf("Model.NGL = %d, want 99", cfg.Model.NGL)
	}
	if cfg.Inference.Concurrency != 2 {
		t.Errorf("Inference.Concurrency = %d, want 2", cfg.Inference.Concurrency)
	}
	// keys absent from yaml keep defaults
	if cfg.Model.Threads != 4 {
		t.Errorf("Model.Threads = %d, want default 4", cfg.Model.Threads)
	}
}

func TestLoadEnvOverridesYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("server:\n  port: 9090\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MU_SERVER_PORT", "7070")
	t.Setenv("MU_MODEL_BACKEND", "yzma")
	t.Setenv("MU_MODEL_NGL", "42")
	t.Setenv("MU_MODEL_TEMP", "0.3")
	t.Setenv("MU_INFERENCE_PER_PAGE_TIMEOUT", "90s")
	t.Setenv("MU_MODEL_N_BATCH_SLOTS", "3")
	t.Setenv("MU_MODEL_RESCUE", "false")
	t.Setenv("MU_MODEL_RESCUE_CTX", "8192")
	t.Setenv("MU_PIPELINE_PAGE_CONCURRENCY", "4")
	t.Setenv("MU_LOG_LEVEL", "debug")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Server.Port != 7070 {
		t.Errorf("Server.Port = %d, want 7070 (env beats yaml)", cfg.Server.Port)
	}
	if cfg.Model.Backend != "yzma" {
		t.Errorf("Model.Backend = %q, want yzma", cfg.Model.Backend)
	}
	if cfg.Model.NGL != 42 {
		t.Errorf("Model.NGL = %d, want 42", cfg.Model.NGL)
	}
	if cfg.Model.Temp != 0.3 {
		t.Errorf("Model.Temp = %v, want 0.3", cfg.Model.Temp)
	}
	if cfg.Inference.PerPageTimeout != 90*time.Second {
		t.Errorf("Inference.PerPageTimeout = %v, want 90s", cfg.Inference.PerPageTimeout)
	}
	if cfg.Model.Slots != 3 {
		t.Errorf("Model.Slots = %d, want 3", cfg.Model.Slots)
	}
	if cfg.Model.Rescue {
		t.Error("Model.Rescue = true, want false from MU_MODEL_RESCUE")
	}
	if cfg.Model.RescueCtx != 8192 {
		t.Errorf("Model.RescueCtx = %d, want 8192", cfg.Model.RescueCtx)
	}
	if cfg.Pipeline.PageConcurrency != 4 {
		t.Errorf("Pipeline.PageConcurrency = %d, want 4", cfg.Pipeline.PageConcurrency)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("Log.Level = %q, want debug", cfg.Log.Level)
	}
}

func TestLoadEnvInvalidNumber(t *testing.T) {
	t.Setenv("MU_SERVER_PORT", "not-a-number")
	if _, err := Load(""); err == nil {
		t.Fatal("Load() with invalid MU_SERVER_PORT should error")
	}
}

func TestNormalizeClampsBatchKnobs(t *testing.T) {
	t.Setenv("MU_MODEL_N_BATCH_SLOTS", "99")
	t.Setenv("MU_MODEL_N_UBATCH", "-1")
	t.Setenv("MU_MODEL_CTX_SIZE", "4096")
	t.Setenv("MU_MODEL_RESCUE_CTX", "-1")
	t.Setenv("MU_PIPELINE_PAGE_CONCURRENCY", "99")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Model.Slots != 8 {
		t.Errorf("Model.Slots = %d, want clamp to 8", cfg.Model.Slots)
	}
	if cfg.Model.UBatch != 0 {
		t.Errorf("Model.UBatch = %d, want 0 (negative = library default)", cfg.Model.UBatch)
	}
	if cfg.Model.RescueCtx != 0 {
		t.Errorf("Model.RescueCtx = %d, want 0 (negative = same as ctx_size)", cfg.Model.RescueCtx)
	}
	if cfg.Pipeline.PageConcurrency != 8 {
		t.Errorf("Pipeline.PageConcurrency = %d, want clamp to 8", cfg.Pipeline.PageConcurrency)
	}
}

func TestLoadMissingYAMLFileErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("Load() with nonexistent explicit yaml path should error")
	}
}
