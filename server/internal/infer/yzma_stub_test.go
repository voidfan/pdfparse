//go:build !llamacpp

package infer

import (
	"strings"
	"testing"
)

func TestNewYzmaWithoutBuildTag(t *testing.T) {
	// 默认构建（无 llamacpp tag）应返回带提示的错误而不是 panic
	_, err := New("yzma", Options{ModelPath: "m.gguf", MMProjPath: "p.gguf"})
	if err == nil {
		t.Fatal("New(yzma) without llamacpp tag should error")
	}
	if !strings.Contains(err.Error(), "llamacpp") {
		t.Errorf("error should mention build tag llamacpp: %v", err)
	}
}
