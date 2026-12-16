//go:build !llamacpp

package infer

import "errors"

// newYzma 在非 llamacpp 构建下不可用。
func newYzma(opts Options) (InferenceBackend, error) {
	_ = opts
	return nil, errors.New("infer: yzma backend requires building with -tags llamacpp")
}
