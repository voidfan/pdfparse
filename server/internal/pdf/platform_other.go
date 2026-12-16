//go:build !darwin

package pdf

// newPlatformRenderer is a no-op on platforms without a native renderer;
// callers fall back to PDFium.
func newPlatformRenderer(Options) (Renderer, error) { return nil, errPlatformUnsupported }
