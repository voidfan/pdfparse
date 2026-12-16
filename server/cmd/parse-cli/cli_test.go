package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mineru/server/internal/result"
)

func writePNG(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "page.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunImageMockToOutDir(t *testing.T) {
	dir := t.TempDir()
	in := writePNG(t, dir)
	out := filepath.Join(dir, "out")
	var stdout bytes.Buffer

	err := run([]string{"-input", in, "-out", out, "-backend", "mock"}, &stdout)
	if err != nil {
		t.Fatalf("run() error = %v (stdout=%s)", err, stdout.String())
	}

	data, err := os.ReadFile(filepath.Join(out, "result.json"))
	if err != nil {
		t.Fatalf("result.json: %v", err)
	}
	var doc result.Document
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("result.json invalid: %v", err)
	}
	if doc.Meta.Pages != 1 || len(doc.Pages) != 1 {
		t.Errorf("doc pages = %d/%d, want 1/1", doc.Meta.Pages, len(doc.Pages))
	}
	if _, err := os.Stat(filepath.Join(out, "full.md")); err != nil {
		t.Errorf("full.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "page_000.md")); err != nil {
		t.Errorf("page_000.md missing: %v", err)
	}
	if !strings.Contains(stdout.String(), "succeeded") {
		t.Errorf("stdout missing summary: %q", stdout.String())
	}
}

func TestRunImageMockToStdout(t *testing.T) {
	dir := t.TempDir()
	in := writePNG(t, dir)
	var stdout bytes.Buffer
	if err := run([]string{"-input", in, "-backend", "mock"}, &stdout); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Mock") {
		t.Errorf("stdout missing markdown: %q", stdout.String())
	}
}

func TestRunMissingInputFlag(t *testing.T) {
	var stdout bytes.Buffer
	if err := run([]string{}, &stdout); err == nil {
		t.Fatal("run() without -input should error")
	}
}

func TestRunInputFileNotFound(t *testing.T) {
	var stdout bytes.Buffer
	if err := run([]string{"-input", "no-such-file.png"}, &stdout); err == nil {
		t.Fatal("run() with missing file should error")
	}
}

func TestRunUnknownBackend(t *testing.T) {
	dir := t.TempDir()
	in := writePNG(t, dir)
	var stdout bytes.Buffer
	if err := run([]string{"-input", in, "-backend", "bogus"}, &stdout); err == nil {
		t.Fatal("run() with bogus backend should error")
	}
}
