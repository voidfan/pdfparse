//go:build llamacpp

// yzma_rescue.go — the dedicated rescue context.
//
// The main context is a multi-sequence batcher: with kv_unified=false llama.cpp splits
// n_ctx into mutually isolated segments by n_seq_max (n_ctx_seq = n_ctx / n_seq_max). So a
// request's physical limit in the main context is only ctx_size/slots — a request needing
// more generation than that hits rc=1 (NoKvSlot) at the same position no matter how many
// times it restarts, and its content can only be truncated.
//
// This maintains a second context: the same model weights, n_seq_max=1, with n_ctx_seq
// equal to the whole ctx_size, to re-run such requests exclusively once. It is lazily
// created (allocated only when first truly needed, costing about ctx_size worth of KV),
// used serially, and falls back to "partial success" on failure — never worse than no
// rescue.
package infer

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/hybridgroup/yzma/pkg/llama"
	"github.com/hybridgroup/yzma/pkg/mtmd"
)

// rescueSeq is the sole sequence id in the rescue context.
const rescueSeq llama.SeqId = 0

const (
	// minRescueWindow is the minimum remaining time for which a rescue attempt is still
	// worthwhile (the request ctx carries a page-level deadline). Rescue re-prefills from
	// scratch and regenerates, so too little time left only wastes it.
	minRescueWindow = 15 * time.Second
	// rescueGrace is the wrap-up time rescue reserves before the deadline: better to return
	// half (partial success) than to let the page time out — a page timeout fails the whole
	// document.
	rescueGrace = 2 * time.Second
)

// errRescueDeadline indicates rescue wrapped up early because the page-level deadline is
// approaching.
var errRescueDeadline = errors.New("infer/yzma: rescue deadline reached")

// rescueState is the rescue context and its decode state. The rescue context serves only
// one request, so it does not need the scheduler's slot/batching logic.
type rescueState struct {
	lctx    llama.Context
	mem     llama.Memory
	sampler llama.Sampler
	batch   llama.Batch
	batchOK bool
	perSeq  int   // number of positions available to a single sequence (= whole ctx_size - reserve)
	nBatch  int32 // logical batch size during prefill
}

func (r *rescueState) free() {
	if r == nil {
		return
	}
	if r.batchOK {
		_ = llama.BatchFree(r.batch)
		r.batchOK = false
	}
	if r.sampler != 0 {
		llama.SamplerFree(r.sampler)
		r.sampler = 0
	}
	if r.lctx != 0 {
		_ = llama.Free(r.lctx)
		r.lctx = 0
	}
	r.mem = 0
}

// ensureRescue lazily creates the rescue context. A creation failure is recorded only
// once: failures are almost always out of memory, and retrying the allocation on every
// request would only drag down the main path.
func (b *yzmaBackend) ensureRescue() (*rescueState, error) {
	if b.rescue != nil {
		return b.rescue, nil
	}
	if b.rescueErr != nil {
		return nil, b.rescueErr
	}

	cp := b.rescueParams
	cp.NSeqMax = 1   // exclusive: n_ctx_seq = n_ctx
	cp.KVUnified = 0 // keep consistent with the main context
	switch {
	case b.rescueCtxSize > 0:
		cp.NCtx = uint32(b.rescueCtxSize)
	case b.ctxSz > 0:
		// By default reuse the main context's effective n_ctx (llama.cpp may have adjusted the requested value).
		cp.NCtx = uint32(b.ctxSz)
	}

	start := time.Now()
	lctx, err := llama.InitFromModel(b.model, cp)
	if err != nil {
		b.rescueErr = fmt.Errorf("infer/yzma: init rescue context: %w", err)
		b.log.Warn("rescue context unavailable; kv-limited requests will degrade to partial output",
			"error", err)
		return nil, b.rescueErr
	}

	r := &rescueState{lctx: lctx, batch: llama.BatchInit(1, 0, 1), batchOK: true}
	fail := func(err error) (*rescueState, error) {
		r.free()
		b.rescueErr = err
		b.log.Warn("rescue context unusable; kv-limited requests will degrade to partial output",
			"error", err)
		return nil, err
	}
	if r.mem, err = llama.GetMemory(lctx); err != nil {
		return fail(fmt.Errorf("infer/yzma: rescue memory: %w", err))
	}
	sp := llama.DefaultSamplerParams()
	sp.Temp = b.temp
	if r.sampler = llama.NewSampler(b.model, llama.DefaultSamplers, sp); r.sampler == 0 {
		return fail(errors.New("infer/yzma: rescue sampler init failed"))
	}

	ctx := int(llama.NCtx(lctx))
	if ctx <= 0 {
		ctx = int(cp.NCtx)
	}
	perSeq := ctx - kvReserve
	if n := int(llama.NCtxSeq(lctx)); n > 0 && n < perSeq {
		perSeq = n
	}
	if perSeq < 256 {
		return fail(fmt.Errorf("infer/yzma: rescue context has only %d tokens", perSeq))
	}
	r.perSeq = perSeq
	nb := int(b.nBatch)
	if nb > perSeq {
		nb = perSeq
	}
	if nb < 1 {
		nb = 1
	}
	r.nBatch = int32(nb)

	b.rescue = r
	b.log.Info("rescue context ready",
		"ctx", ctx, "n_ctx_seq", perSeq, "n_batch", r.nBatch,
		"init_ms", time.Since(start).Milliseconds())
	return r, nil
}

// rescueLoop runs rescue requests serially. Rescue exclusively owns the whole context, so it does not run concurrently.
func (b *yzmaBackend) rescueLoop() {
	defer close(b.rescueDone)
	for {
		select {
		case <-b.stop:
			for {
				select {
				case req := <-b.rescueQ:
					answer(req, req.partial, errBackendClosed)
				default:
					return
				}
			}
		case req := <-b.rescueQ:
			b.rescueRun(req)
		}
	}
}

// rescueRun runs one request in the rescue context and returns the result (errors are always degraded to a partial success).
func (b *yzmaBackend) rescueRun(req *batchReq) {
	if err := req.ctx.Err(); err != nil {
		answer(req, "", err)
		return
	}
	select {
	case <-b.stop:
		answer(req, req.partial, errBackendClosed)
		return
	default:
	}
	b.rescueMu.Lock()
	out, err := b.rescueEval(req)
	b.rescueMu.Unlock()

	switch {
	case err == nil:
		answer(req, out, nil)
	case errors.Is(err, errBackendClosed):
		answer(req, out, err)
	case errors.Is(err, ErrPartialOutput):
		// Rescue hit the budget (the output itself is extremely long): if it has more content
		// than the main path, return rescue's, still as a partial success.
		best := out
		if len(req.partial) > len(best) {
			best = req.partial
		}
		answer(req, best, ErrPartialOutput)
	case req.ctx.Err() != nil:
		answer(req, "", req.ctx.Err())
	default:
		// Rescue also failed: return the more complete of the two (the main context's half or
		// rescue's half), handled as a "partial success" so the caller keeps the content and
		// moves on.
		best := req.partial
		if len(out) > len(best) {
			best = out
		}
		b.log.Warn("rescue failed; returning partial output",
			"task", req.task.String(), "error", err,
			"partial_chars", len(best), "main_chars", len(req.partial), "rescue_chars", len(out))
		answer(req, best, ErrPartialOutput)
	}
}

// rescueEval re-runs one recognition from scratch in the rescue context. The rescue context
// has n_seq_max=1, so a single request's budget is the whole ctx_size (not ctx_size/slots).
func (b *yzmaBackend) rescueEval(req *batchReq) (string, error) {
	r, err := b.ensureRescue()
	if err != nil {
		return "", err
	}
	// The deadline may have drawn near while queued: not worth spending another prefill.
	if dl, ok := req.ctx.Deadline(); ok && time.Until(dl) < minRescueWindow {
		return "", errRescueDeadline
	}

	chunks, bitmap, err := b.buildChunks(req)
	if err != nil {
		return "", err
	}
	defer mtmd.InputChunksFree(chunks)
	defer mtmd.BitmapFree(bitmap)

	// The budget is computed by KV cell count (an image is nx*ny, not the max(nx,ny) reported
	// by mtmd); see chunksCells.
	cells := chunksCells(chunks)
	if cells >= r.perSeq {
		return "", fmt.Errorf("infer/yzma: rescue prompt needs %d kv cells, over the rescue budget %d", cells, r.perSeq)
	}
	// Exclusively owns one sequence: clear the whole block before each re-run, so residual pollution is not a concern.
	if err := llama.MemoryClear(r.mem, true); err != nil {
		return "", fmt.Errorf("infer/yzma: rescue kv clear: %w", err)
	}

	start := time.Now()
	var nPast llama.Pos
	if rc := b.evalChunks(r.lctx, chunks, rescueSeq, r.nBatch, &nPast); rc != 0 {
		return "", fmt.Errorf("infer/yzma: rescue eval chunks failed rc=%d", rc)
	}
	prefillMS := time.Since(start).Milliseconds()
	promptTokens := int(nPast)
	if promptTokens < 1 {
		return "", fmt.Errorf("infer/yzma: rescue prompt used %d positions", promptTokens)
	}
	maxGen := genBudget(r.perSeq, cells, b.rescueMaxTok)

	var out bytes.Buffer
	piece := make([]byte, 128)
	llama.SamplerReset(r.sampler)
	tok := llama.SamplerSample(r.sampler, r.lctx, -1)
	pos, gen := nPast, 0
	for {
		if llama.VocabIsEOG(b.vocab, tok) {
			break
		}
		if l := llama.TokenToPiece(b.vocab, tok, piece, 0, true); l > 0 {
			out.Write(piece[:min(int(l), len(piece))])
		}
		gen++
		if gen >= maxGen {
			// As above: return as a partial success so the pipeline flags the page as truncated
			// rather than treating it as complete output.
			b.log.Warn("rescue output truncated at rescue budget",
				"task", req.task.String(), "prompt_tokens", promptTokens, "prompt_cells", cells,
				"max_tokens", maxGen)
			return out.String(), ErrPartialOutput
		}
		if err := req.ctx.Err(); err != nil {
			return out.String(), err
		}
		// Page-level deadline approaching: wrap up early and return half, avoiding dragging the
		// whole page (or even the whole document) into a timeout.
		if dl, ok := req.ctx.Deadline(); ok && time.Until(dl) < rescueGrace {
			return out.String(), errRescueDeadline
		}
		// Exit promptly on shutdown: Close must wait for this loop to end before releasing the
		// llama handles.
		select {
		case <-b.stop:
			return out.String(), errBackendClosed
		default:
		}
		if err := r.batch.Clear(); err != nil {
			return out.String(), fmt.Errorf("infer/yzma: rescue batch clear: %w", err)
		}
		if err := r.batch.Add(tok, pos, []llama.SeqId{rescueSeq}, true); err != nil {
			return out.String(), fmt.Errorf("infer/yzma: rescue batch add: %w", err)
		}
		pos++
		if rc, err := llama.Decode(r.lctx, r.batch); err != nil {
			return out.String(), fmt.Errorf("infer/yzma: rescue decode: %w", err)
		} else if rc != 0 {
			return out.String(), fmt.Errorf("infer/yzma: rescue decode rc=%d", rc)
		}
		tok = llama.SamplerSample(r.sampler, r.lctx, -1)
	}

	b.log.Info("request rescued in dedicated context",
		"task", req.task.String(), "prompt_tokens", promptTokens, "prompt_cells", cells,
		"gen_tokens", gen,
		"chars", out.Len(), "prefill_ms", prefillMS,
		"total_ms", time.Since(start).Milliseconds())
	return out.String(), nil
}
