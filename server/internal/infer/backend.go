// Package infer defines the inference backend abstraction: in-process VLM single-page recognition.
//
// The real backend yzma (llama.cpp purego FFI) is only available in the -tags llamacpp build;
// the default build provides the mock backend for end-to-end development and testing without a model.
package infer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"time"

	"mineru/server/internal/prompt"
)

// ErrPartialOutput indicates the backend ended generation early due to a resource issue
// (typically an unrecoverable KV cache exhaustion), returning only the content generated
// so far. Callers should treat this as "partial success": use the returned text and log a
// warning, rather than failing the whole page or even the whole document — losing the tail
// of one block is far better than discarding dozens of already-parsed pages.
var ErrPartialOutput = errors.New("infer: partial output")

// Options are the backend initialization parameters. The Mock* fields are only used by the mock backend.
type Options struct {
	ModelPath  string
	MMProjPath string
	LibDir     string // llama.cpp shared library directory (yzma)
	NGPU       int    // number of GPU offload layers
	Threads    int
	NumCtx     int
	MaxTokens  int
	Temp       float32
	// PromptReserve is the margin reserved within ctx_size for prompt/vision tokens.
	PromptReserve int
	// UBatch is llama.cpp's physical batch size n_ubatch: how many prompt/vision
	// tokens a single llama_decode can consume. 0 means do not override (library
	// default 512). A page image has about 1k vision tokens; increasing it reduces
	// the number of batches.
	UBatch int
	// FlashAttn controls flash attention: "auto" (default) | "on" | "off".
	FlashAttn string
	// Slots is the number of slots for multi-sequence batching (llama n_seq_max): the
	// upper bound on concurrently decoding requests. 1 = disable batching (fall back to
	// single-sequence serial). ctx_size is split evenly into Slots parts, each being the
	// prompt+generation budget for one sequence.
	Slots int
	// KVUnified makes all sequences share one whole KV block (llama kv_unified).
	// Batching relies on "each sequence exclusively owning ctx_size/Slots", so it is
	// disabled by default.
	KVUnified bool
	// Rescue enables the "rescue context": the main context splits n_ctx by Slots, so a
	// single request's physical limit is only ctx_size/Slots; requests exceeding it can
	// never fit no matter how many times the main path restarts. When enabled, a context
	// with n_seq_max=1 (n_ctx_seq = the whole ctx_size) is lazily created on first need
	// so such requests can be re-run exclusively, preserving their content; the cost is an
	// extra KV (about 0.5GB) and serial computation.
	Rescue bool
	// RescueCtx is the n_ctx of the rescue context; 0 = same as NumCtx.
	RescueCtx int
	// LLAMALog enables llama.cpp's own logging (for diagnostics, disabled by default).
	LLAMALog bool

	MockLatency time.Duration
}

// InferenceBackend performs a single VLM recognition on a single-page image.
type InferenceBackend interface {
	// Recognize recognizes the image according to the task type (e.g. whole-page to
	// markdown) and returns the model's raw output.
	Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error)
	// Health probes backend availability (model loaded, shared library callable).
	Health() error
	Close() error
}

// New constructs a backend by name: "mock" | "yzma".
func New(kind string, opts Options) (InferenceBackend, error) {
	switch kind {
	case "mock":
		return newMock(opts), nil
	case "yzma":
		return newYzma(opts)
	default:
		return nil, fmt.Errorf("infer: unknown backend %q (want mock|yzma)", kind)
	}
}
