//go:build !llamacpp

package infer

import (
	"strings"
	"testing"
)

func TestNewYzmaWithoutBuildTag(t *testing.T) {
	// The default build (no llamacpp tag) should return an informative error rather than panic
	_, err := New("yzma", Options{ModelPath: "m.gguf", MMProjPath: "p.gguf"})
	if err == nil {
		t.Fatal("New(yzma) without llamacpp tag should error")
	}
	if !strings.Contains(err.Error(), "llamacpp") {
		t.Errorf("error should mention build tag llamacpp: %v", err)
	}
}
