//go:build !llamacpp

package infer

import "errors"

// newYzma is unavailable in non-llamacpp builds.
func newYzma(opts Options) (InferenceBackend, error) {
	_ = opts
	return nil, errors.New("infer: yzma backend requires building with -tags llamacpp")
}
