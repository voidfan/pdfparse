//go:build llamacpp

// yzma_batch.go — the multi-sequence batch scheduler.
//
// When a single llama_decode decodes only one token, a 1.2B model spends almost all of
// its time reading weights while compute sits idle. So multiple recognition requests
// (different blocks of the same page, or requests from different pages) are assigned to
// different sequences: prefill is completed independently for each, then every step packs
// the next token of all active sequences into the same llama_batch to decode together,
// amortizing weight reads across requests.
//
// Constraint: ctx_size is split evenly into slots, and each sequence can use only perSeq;
// a request whose prompt exceeds the budget is rejected outright (rather than silently
// truncating the prompt).
package infer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hybridgroup/yzma/pkg/llama"
	"github.com/hybridgroup/yzma/pkg/mtmd"

	"mineru/server/internal/prompt"
)

// batchWindow is how long the scheduler waits after receiving the first request to fill
// a batch (millisecond scale, negligible relative to the hundreds of milliseconds of a
// single recognition).
const batchWindow = 2 * time.Millisecond

// maxSlotRestarts is the upper bound on how many times one sequence may be restarted due
// to KV exhaustion within a single recognition. Re-prefilling after a full clear almost
// always recovers; repeated failures indicate a budget/configuration problem, and retrying
// only spins idly.
const maxSlotRestarts = 2

// maxResidueClears is the maximum number of times to proactively clear the whole block
// after detecting residual KV. Only a few are allowed to prevent a mismatched detection
// threshold from triggering a clear on every request (which would collapse throughput).
const maxResidueClears = 2

// maxKVIsolations is the maximum number of sequences to isolate in one KV failure: after
// isolating one, retry as-is; if it still fails, isolate another. The cap is small because
// a truly full cache should go through clear-and-requeue, not push every in-flight request
// to the rescue context (rescue is serial and exclusive, re-running each from scratch).
const maxKVIsolations = 2

var errBackendClosed = errors.New("infer/yzma: backend closed")

// kvSlotError indicates llama cannot find enough KV cells (rc=1, NoKvSlot), possibly
// during decode (llama_decode) or prefill (mtmd helper eval). Such failures can be
// recovered by "clearing the whole cache + re-prefilling in-flight requests" without
// failing the task.
type kvSlotError struct {
	stage string // decode | prefill
	rc    int32
}

func (e kvSlotError) Error() string {
	return fmt.Sprintf("infer/yzma: %s failed rc=%d", e.stage, e.rc)
}

// errHandedOff indicates the request has been handed off to the rescue context (or
// degraded as a partial success) — the result has already been sent, so the scheduler
// must not send another.
var errHandedOff = errors.New("infer/yzma: request handed off")

type batchReq struct {
	ctx  context.Context
	task prompt.Task
	w, h int
	rgb  []byte
	resp chan batchResp

	// restarts is how many times this request has been restarted due to KV exhaustion;
	// exceeding maxSlotRestarts degrades it.
	restarts int
	// stuck means that after clearing the cache it hit KV exhaustion at exactly the same
	// position (prompt + number of generated tokens): this request itself does not fit,
	// rather than the cache being dirty; restarting would just re-run the same stretch of
	// generation (possibly hundreds of seconds), so degrade directly.
	stuck bool
	// failSeen/failPrompt/failPos record the position of the last KV exhaustion, used to
	// determine stuck.
	failSeen            bool
	failPrompt, failPos int

	// partial is the content already generated in the main context. It is saved before the
	// request is handed off to the rescue context for a re-run: if rescue also fails (or the
	// queue cannot accept it), it is returned as a partial success, no worse than no rescue.
	partial string
}

type batchResp struct {
	out string
	err error
}

// yzmSlot is a llama sequence and its decode state.
type yzmSlot struct {
	seq     llama.SeqId
	sampler llama.Sampler

	busy   bool
	req    *batchReq
	out    bytes.Buffer
	token  llama.Token
	ready  bool      // token pending decode
	pos    llama.Pos // position of the next token to decode
	gen    int       // number of generated tokens
	maxGen int

	// batchPos is the position the token was written at in this decode. The position is
	// advanced only after a successful decode (see decodeStep): if advanced on failure, a
	// retry would leave a hole in the KV and later attention would read misaligned history.
	batchPos llama.Pos

	batchIdx int32 // index within this decode; -1 means not participating

	start        time.Time
	promptTokens int // number of **positions** used by prefill (under M-RoPE an image counts only max(nx,ny))
	promptCells  int // number of **KV cells** used by prefill (an image counts nx*ny) — the budget is computed from this
	prefillMS    int64
}

// run is the sole caller of llama: receive requests → assign slots and prefill → decode one batched step, looping.
func (b *yzmaBackend) run() {
	defer close(b.done)
	batch := llama.BatchInit(int32(len(b.slots)), 0, 1)
	defer func() { _ = llama.BatchFree(batch) }()
	piece := make([]byte, 128)
	var pending []*batchReq

	for {
		select {
		case <-b.stop:
			b.failAll(errBackendClosed)
			for _, req := range pending {
				req.resp <- batchResp{err: errBackendClosed}
			}
			// On shutdown, answer requests still in the queue so callers do not wait forever.
			for {
				select {
				case req := <-b.reqCh:
					req.resp <- batchResp{err: errBackendClosed}
				default:
					return
				}
			}
		default:
		}

		// 1) Collect requests: when idle, block for the first request and open the batch
		//    window; otherwise only drain non-blockingly.
		if b.activeSlots() == 0 && len(pending) == 0 {
			select {
			case req := <-b.reqCh:
				pending = append(pending, req)
				pending = b.drain(pending, batchWindow)
			case <-b.stop:
				continue
			}
		} else {
			pending = b.drain(pending, 0)
		}

		// 2) Models that cannot reclaim KV per sequence: once all sequences are idle, clear
		//    the whole block once before admitting new requests; otherwise residual KV cells
		//    pollute the attention of new sequences.
		if b.needClear && b.activeSlots() == 0 {
			if err := llama.MemoryClear(b.mem, true); err != nil {
				b.log.Warn("kv clear failed", "error", err)
			}
			b.needClear = false
		}

		// 3) Admit: empty slot + uncanceled request → prefill. When needClear has not been
		//    cleared, do not admit; wait until all in-flight sequences end, then clear at once.
		for !b.needClear && len(pending) > 0 {
			req := pending[0]
			if err := req.ctx.Err(); err != nil {
				pending = pending[1:]
				req.resp <- batchResp{err: err}
				continue
			}
			sl := b.freeSlot()
			if sl == nil {
				break // slots are full; admit the rest next round
			}
			pending = pending[1:]
			if err := b.prefill(sl, req, piece); err != nil {
				b.releaseSlot(sl)
				if errors.Is(err, errHandedOff) {
					// Already handed off to rescue/degraded in prefill: the result is sent, do not send again.
					continue
				}
				var kvErr kvSlotError
				if errors.As(err, &kvErr) {
					// Hit KV exhaustion during prefill: clear the whole block and requeue (extra=this request).
					// If this request has used up its restarts, recoverKV has already degraded and returned it.
					if reqs, ok := b.recoverKV(req); ok {
						pending = append(reqs, pending...)
					}
					continue
				}
				req.resp <- batchResp{err: err}
			}
		}

		if b.activeSlots() == 0 {
			continue
		}
		if err := b.decodeStep(batch, piece); err != nil {
			var kvErr kvSlotError
			if errors.As(err, &kvErr) {
				// Isolate first: a whole-batch failure usually has only one sequence that does not
				// fit; pull it out and retry as-is, so the affected sequences keep their generated
				// tokens (and skip redoing vision encoding). Only when isolation is inconclusive do
				// we clear the whole block and requeue.
				if b.kvIsolate() {
					continue
				}
				// Clear the cache for the whole batch of in-flight requests and re-prefill (the rest
				// queue up first); requests out of restarts are degraded and returned by recoverKV,
				// no longer dragging down the same batch.
				if reqs, ok := b.recoverKV(nil); ok {
					pending = append(reqs, pending...)
				}
				continue
			}
			b.failAll(err)
		}
	}
}

// blameKV picks, among the current positions of several in-flight sequences (pos, in the
// same order as the candidates), the one most likely to "not fit by itself": the one with
// the furthest-forward position.
//
// It uses two criteria; if either holds, that sequence is blamed:
//   - nearBudget: position has reached 3/4 of the per-sequence budget — a pure budget
//     problem, retrying cannot succeed;
//   - outlier: position ≥ twice the second largest (with a constant margin of 64) — one
//     abnormally long output is dragging down the other normal requests in the batch.
//
// If neither holds, no single sequence can be pinpointed (more like a whole-block cache
// problem); ok=false and the caller should clear the cache and requeue, rather than
// pushing in-flight requests to rescue one by one.
func blameKV(pos []int, perSeq int) (i int, nearBudget, outlier, ok bool) {
	if len(pos) == 0 {
		return 0, false, false, false
	}
	top1, top2 := pos[0], -1
	for k := 1; k < len(pos); k++ {
		switch {
		case pos[k] > top1:
			top1, top2, i = pos[k], top1, k
		case pos[k] > top2:
			top2 = pos[k]
		}
	}
	if top2 < 0 {
		top2 = 0
	}
	nearBudget = perSeq > 0 && top1*4 >= perSeq*3
	outlier = len(pos) > 1 && top1 >= 2*top2+64
	return i, nearBudget, outlier, nearBudget || outlier
}

// kvIsolate handles "the whole batch returned rc=1 because KV does not fit": rc=1 is a
// **whole-batch** failure (llama.cpp gives up on the batch in the prepare phase), but
// usually only one sequence truly has nowhere to fit — the one whose output grew absurdly
// long; the others are just collateral damage. The most suspicious sequence is handed to
// the rescue context (or degraded) and its slot released, while the rest continue in
// place: no need to clear the cache, re-prefill (including vision encoding), or re-run
// already-generated tokens.
//
// Returning true means one sequence was isolated; the caller should retry this decode as-is.
func (b *yzmaBackend) kvIsolate() bool {
	if b.kvIsolations >= maxKVIsolations {
		return false
	}
	var cand []*yzmSlot
	pos := make([]int, 0, len(b.slots))
	for _, sl := range b.slots {
		if !sl.busy || sl.batchIdx < 0 || sl.req == nil {
			continue
		}
		cand = append(cand, sl)
		pos = append(pos, int(sl.pos))
	}
	i, nearBudget, outlier, ok := blameKV(pos, b.perSeq)
	if !ok {
		return false
	}
	blame := cand[i]
	b.kvIsolations++
	b.log.Warn("kv exhausted for a single sequence; isolating it instead of restarting the batch",
		"seq", int(blame.seq), "task", blame.req.task.String(),
		"pos", pos[i], "next_pos", secondPos(pos), "per_seq", b.perSeq, "busy", len(cand),
		"near_budget", nearBudget, "outlier", outlier)
	b.handOff(blame.req, "kv cache exhausted for this sequence")
	return true
}

// secondPos returns the second largest position (for logging: to tell whether "one stands alone").
func secondPos(pos []int) int {
	top1, top2 := -1, -1
	for _, p := range pos {
		if p > top1 {
			top1, top2 = p, top1
		} else if p > top2 {
			top2 = p
		}
	}
	if top2 < 0 {
		return 0
	}
	return top2
}

// degrade returns a request as a "partial success": one still in a slot ends along with
// its already generated content; one not in a slot (failed during prefill, or already
// handed to rescue) gets req.partial.
func (b *yzmaBackend) degrade(req *batchReq) {
	for _, sl := range b.slots {
		if sl.busy && sl.req == req {
			b.log.Warn("kv cache unrecoverable; returning partial output",
				"seq", int(sl.seq), "task", req.task.String(), "restarts", req.restarts,
				"prompt_tokens", sl.promptTokens, "gen_tokens", sl.gen,
				"chars", sl.out.Len())
			b.finish(sl, sl.out.String(), ErrPartialOutput)
			return
		}
	}
	b.log.Warn("kv cache unrecoverable; returning partial output",
		"task", req.task.String(), "restarts", req.restarts, "chars", len(req.partial))
	answer(req, req.partial, ErrPartialOutput)
}

// handOff gives a request that does not fit in the main context to the rescue context for
// an exclusive re-run (degrades directly when rescue is disabled). Its slot and KV in the
// main context are reclaimed too: rescue is a "re-run from scratch", so keeping the slot
// would only make it hit rc=1 at the same spot again and drag the rest of the batch down.
func (b *yzmaBackend) handOff(req *batchReq, reason string) {
	for _, sl := range b.slots {
		if sl.busy && sl.req == req {
			req.partial = sl.out.String()
			b.log.Warn("request cannot continue in the main context; releasing its slot",
				"seq", int(sl.seq), "reason", reason, "task", req.task.String(),
				"restarts", req.restarts, "prompt_tokens", sl.promptTokens,
				"gen_tokens", sl.gen, "partial_chars", len(req.partial))
			b.releaseSlot(sl)
			break
		}
	}
	if b.rescueQ == nil {
		b.degrade(req)
		return
	}
	// Do not rescue when too little time remains: rescue re-prefills from scratch and
	// regenerates, and if it cannot finish it not only fails to save the content but also
	// crosses the page-level deadline — a page timeout is fatal to the whole document, so a
	// partial success beats failing the whole job.
	if dl, ok := req.ctx.Deadline(); ok && time.Until(dl) < minRescueWindow {
		b.log.Warn("not enough time left for a rescue attempt; returning partial output",
			"reason", reason, "task", req.task.String(),
			"remaining", time.Until(dl).Round(time.Second))
		b.degrade(req)
		return
	}
	select {
	case b.rescueQ <- req:
		b.log.Info("request queued for rescue context",
			"reason", reason, "task", req.task.String(), "partial_chars", len(req.partial))
	default:
		// Rescue is slow (it exclusively owns the whole context), so do not block the
		// scheduling loop when the queue is full.
		b.log.Warn("rescue queue is full; returning partial output instead",
			"reason", reason, "task", req.task.String())
		b.degrade(req)
	}
}

// answer returns the result; resp has a one-slot buffer and the caller may have already
// returned due to timeout/cancellation, so it need not block.
func answer(req *batchReq, out string, err error) {
	select {
	case req.resp <- batchResp{out: out, err: err}:
	default:
	}
}

// drain collects queued requests until slots are full or the window ends; window<=0 means
// a non-blocking drain only.
func (b *yzmaBackend) drain(pending []*batchReq, window time.Duration) []*batchReq {
	var deadline <-chan time.Time
	if window > 0 {
		t := time.NewTimer(window)
		defer t.Stop()
		deadline = t.C
	}
	for len(pending) < len(b.slots) {
		select {
		case req := <-b.reqCh:
			pending = append(pending, req)
			continue
		case <-b.stop:
			return pending
		default:
		}
		if deadline == nil {
			return pending
		}
		select {
		case req := <-b.reqCh:
			pending = append(pending, req)
		case <-deadline:
			return pending
		case <-b.stop:
			return pending
		}
	}
	return pending
}

// prefill performs one prefill (including vision encoding) for a request and samples the first token.
func (b *yzmaBackend) prefill(sl *yzmSlot, req *batchReq, piece []byte) error {
	chunks, bitmap, err := b.buildChunks(req)
	if err != nil {
		return err
	}
	defer mtmd.InputChunksFree(chunks)
	defer mtmd.BitmapFree(bitmap)

	// The budget is computed by **number of KV cells**, not the n_pos reported by mtmd (see chunksCells).
	cells := chunksCells(chunks)
	if cells >= b.perSeq {
		// This prompt itself does not fit in the "KV split by slot" (under a large image +
		// M-RoPE an image occupies nx*ny cells): retrying in the main context is futile. The
		// rescue context's n_ctx_seq is the whole ctx_size, which usually fits — hand it over
		// rather than leaving the block's content empty. When rescue is unavailable, handOff
		// returns a partial success directly.
		b.handOff(req, fmt.Sprintf("prompt needs %d kv cells, over the per-sequence budget %d", cells, b.perSeq))
		return errHandedOff
	}

	// The slot may have been used by a previous request: clear this sequence's KV first
	// (touching only itself, not affecting other sequences).
	b.dropSeq(sl.seq)

	start := time.Now()
	var nPast llama.Pos
	if rc := b.evalChunks(b.lctx, chunks, sl.seq, b.nBatch, &nPast); rc != 0 {
		b.dropSeq(sl.seq)
		if rc == 1 {
			// The cells needed by prefill do not fit: let the scheduler clear the cache and requeue.
			return kvSlotError{stage: "prefill", rc: 1}
		}
		return fmt.Errorf("infer/yzma: eval chunks failed rc=%d", rc)
	}
	prefill := time.Since(start)
	// nPast is a **position** (under M-RoPE an image advances only max(nx,ny)), and generation
	// continues from it; the budget deducts cell count, and the two must not be mixed. (A past
	// bug: using nPast as the cell count to compute the generation budget over-counted
	// hundreds to thousands of cells for image requests, inevitably hitting rc=1 mid-sequence.)
	promptTokens := int(nPast)
	if promptTokens < 1 || cells >= b.perSeq {
		b.dropSeq(sl.seq)
		return fmt.Errorf("infer/yzma: prompt used %d positions / %d cells of %d per sequence",
			promptTokens, cells, b.perSeq)
	}

	maxGen := genBudget(b.perSeq, cells, b.maxTok)

	sl.busy = true
	sl.req = req
	sl.out.Reset()
	sl.gen = 0
	sl.pos = nPast
	sl.maxGen = maxGen
	sl.start = time.Now()
	sl.promptTokens = promptTokens
	sl.promptCells = cells
	sl.prefillMS = prefill.Milliseconds()
	sl.ready = false
	llama.SamplerReset(sl.sampler)

	// The last decode of prefill carries logits_last; idx=-1 is the position of the last token.
	b.advance(sl, llama.SamplerSample(sl.sampler, b.lctx, -1), piece)
	return nil
}

// buildChunks encodes a request into mtmd input chunks (template text + image). The caller
// is responsible for InputChunksFree(chunks) and BitmapFree(bitmap), and the bitmap must
// live until HelperEvalChunks finishes (image chunks actually read it during eval).
func (b *yzmaBackend) buildChunks(req *batchReq) (mtmd.InputChunks, mtmd.Bitmap, error) {
	bitmap := mtmd.BitmapInit(uint32(req.w), uint32(req.h), req.rgb)
	if bitmap == 0 {
		return 0, 0, errors.New("infer/yzma: bitmap init failed")
	}

	messages := []llama.ChatMessage{
		llama.NewChatMessage("user", mtmd.DefaultMarker()+req.task.String()),
	}
	tbuf := make([]byte, 8192)
	tlen := llama.ChatApplyTemplate(b.template, messages, true, tbuf)
	if tlen <= 0 || int(tlen) > len(tbuf) {
		mtmd.BitmapFree(bitmap)
		return 0, 0, errors.New("infer/yzma: chat template apply failed")
	}

	chunks := mtmd.InputChunksInit()
	if chunks == 0 {
		mtmd.BitmapFree(bitmap)
		return 0, 0, errors.New("infer/yzma: input chunks init failed")
	}
	input := mtmd.NewInputText(string(tbuf[:tlen]), true, true)
	b.mtmdMu.Lock()
	rc := mtmd.Tokenize(b.mtmdCtx, chunks, input, []mtmd.Bitmap{bitmap})
	b.mtmdMu.Unlock()
	if rc != 0 {
		mtmd.InputChunksFree(chunks)
		mtmd.BitmapFree(bitmap)
		return 0, 0, fmt.Errorf("infer/yzma: tokenize chunks rc=%d", rc)
	}
	return chunks, bitmap, nil
}

// evalChunks prefills a set of input chunks. The mtmd context (vision encoder) cannot be
// used concurrently: both the main scheduler and the rescue context go through here,
// serialized by mtmdMu.
func (b *yzmaBackend) evalChunks(lctx llama.Context, chunks mtmd.InputChunks, seq llama.SeqId, nBatch int32, nPast *llama.Pos) int32 {
	b.mtmdMu.Lock()
	defer b.mtmdMu.Unlock()
	return mtmd.HelperEvalChunks(b.mtmdCtx, lctx, chunks, 0, seq, nBatch, true, nPast)
}

// decodeStep combines the pending tokens of all active sequences into one batch and
// decodes once, then samples the next token with each sequence's own sampler.
func (b *yzmaBackend) decodeStep(batch llama.Batch, piece []byte) error {
	if err := batch.Clear(); err != nil {
		return fmt.Errorf("infer/yzma: batch clear: %w", err)
	}
	for _, sl := range b.slots {
		sl.batchIdx = -1
		if !sl.busy || !sl.ready {
			continue
		}
		if err := sl.req.ctx.Err(); err != nil {
			b.finish(sl, "", err)
			continue
		}
		if err := batch.Add(sl.token, sl.pos, []llama.SeqId{sl.seq}, true); err != nil {
			return fmt.Errorf("infer/yzma: batch add: %w", err)
		}
		sl.batchPos = sl.pos
		sl.batchIdx = batch.NTokens - 1
	}
	if batch.NTokens == 0 {
		return nil
	}

	if rc, err := llama.Decode(b.lctx, batch); err != nil {
		return fmt.Errorf("infer/yzma: decode: %w", err)
	} else if rc != 0 {
		// rc=1 (NoKvSlot): the KV cache cannot find enough cells. Record each sequence's usage
		// to judge whether the whole block is full or fragmentation caused a contiguous
		// allocation failure. Note this is a **whole-batch** failure: if one sequence has
		// nowhere to fit, the other sequences' tokens in the same batch are not decoded either.
		for _, sl := range b.slots {
			if !sl.busy || sl.batchIdx < 0 {
				continue
			}
			req := sl.req
			same := req.failSeen && req.failPrompt == sl.promptTokens && req.failPos == int(sl.pos)
			req.failSeen = true
			req.failPrompt, req.failPos = sl.promptTokens, int(sl.pos)
			if same && !req.stuck {
				req.stuck = true
				b.log.Warn("kv exhausted again at the same position; restart cannot help",
					"seq", int(sl.seq), "task", req.task.String(),
					"prompt_tokens", sl.promptTokens, "gen_tokens", sl.gen)
			}
			// pos_max is the highest position of this sequence in the KV (the best approximation of
			// its usage cap): if it is far below per_seq yet still rc=1, the problem is not this
			// sequence itself but the whole cache block.
			posMax, _ := llama.MemorySeqPosMax(b.mem, sl.seq)
			b.log.Warn("yzma decode failed",
				"rc", rc, "seq", int(sl.seq), "pos", int64(sl.pos),
				"prompt_tokens", sl.promptTokens, "prompt_cells", sl.promptCells,
				"gen_tokens", sl.gen, "kv_pos_max", int64(posMax),
				"budget", sl.maxGen+sl.promptCells, "ctx", int(llama.NCtx(b.lctx)),
				"n_ctx_seq", int(llama.NCtxSeq(b.lctx)),
				"n_batch_slots", len(b.slots), "kv_unified", b.kvUnified,
				"kv_can_shift", b.canShift)
		}
		return kvSlotError{stage: "decode", rc: int32(rc)}
	}

	for _, sl := range b.slots {
		if sl.batchIdx < 0 || !sl.busy {
			continue
		}
		// Advance the position only after a successful decode: on failure sl.pos stays on this
		// pending token, and a retry (see kvIsolate) puts the same token back at the same
		// position, leaving no hole in the KV.
		sl.pos = sl.batchPos + 1
		b.advance(sl, llama.SamplerSample(sl.sampler, b.lctx, sl.batchIdx), piece)
	}
	b.kvIsolations = 0
	return nil
}

// advance handles one sampling result: write to output, decide whether it is done, or
// queue it for the next decode step.
func (b *yzmaBackend) advance(sl *yzmSlot, tok llama.Token, piece []byte) {
	sl.ready = false
	if llama.VocabIsEOG(b.vocab, tok) {
		b.finish(sl, sl.out.String(), nil)
		return
	}
	if l := llama.TokenToPiece(b.vocab, tok, piece, 0, true); l > 0 {
		sl.out.Write(piece[:min(int(l), len(piece))])
	}
	sl.gen++
	if sl.gen >= sl.maxGen {
		// Do **not** hand off to rescue here: hitting the per-sequence budget means this output
		// is itself extremely long, and re-running in the whole ctx_size would only be slower,
		// very likely crossing the page-level deadline — and a page timeout fails the whole
		// document. Keeping the half content (+ a warning) is far better than wasting dozens of
		// pages. If a genuinely longer single output is needed, increase ctx_size or lower
		// n_batch_slots.
		//
		// Return ErrPartialOutput rather than nil: the pipeline then records
		// "output truncated (backend resource limit)" for the page, so the client knows the
		// content is incomplete (e.g. a half-copied chart data table). This also prevents the
		// upper layer from retrying the same truncation.
		b.log.Warn("yzma output truncated at per-sequence budget",
			"seq", int(sl.seq), "task", sl.req.task.String(),
			"prompt_cells", sl.promptCells, "max_tokens", sl.maxGen, "chars", sl.out.Len())
		b.finish(sl, sl.out.String(), ErrPartialOutput)
		return
	}
	sl.token = tok
	sl.ready = true
}

// finish returns the result and releases the slot.
func (b *yzmaBackend) finish(sl *yzmSlot, out string, err error) {
	req := sl.req
	if req != nil {
		b.log.Debug("yzma recognize",
			"seq", int(sl.seq), "task", req.task.String(),
			"px", fmt.Sprintf("%dx%d", req.w, req.h),
			"prompt_tokens", sl.promptTokens, "prompt_cells", sl.promptCells,
			"gen_tokens", sl.gen,
			"prefill_ms", sl.prefillMS, "total_ms", time.Since(sl.start).Milliseconds(),
			"err", err)
	}
	b.releaseSlot(sl)
	if req != nil {
		select {
		case req.resp <- batchResp{out: out, err: err}:
		default:
		}
	}
}

// releaseSlot reclaims the slot's KV and state (without returning the result).
func (b *yzmaBackend) releaseSlot(sl *yzmSlot) {
	// The last position written by this sequence (it must disappear together after dropSeq).
	last := int64(sl.pos) - 1
	b.dropSeq(sl.seq)
	b.checkResidue(sl.seq, last)
	b.resetSlot(sl)
}

// checkResidue confirms that this sequence really has no cells after seq_rm. Residual
// cells keep occupying the cache: once accumulated until ctx is full, llama_decode
// returns 1 (NoKvSlot) and the whole task fails on any page. The first few residuals are
// queued for a full clear when idle; if every check reports residue (meaning seq_rm is
// ineffective for this model, or the detection threshold mismatches), only record it
// without clearing, falling back to the rc=1 self-healing path to avoid every request
// triggering a full clear and collapsing throughput.
func (b *yzmaBackend) checkResidue(seq llama.SeqId, last int64) {
	if last <= 0 {
		return
	}
	pos, err := llama.MemorySeqPosMax(b.mem, seq)
	if err != nil || int64(pos) < last {
		return
	}
	b.residue++
	b.log.Warn("kv cells survived seq_rm",
		"seq", int(seq), "max_pos", int64(pos), "last_pos", last,
		"count", b.residue, "need_clear", b.residue <= maxResidueClears)
	if b.residue <= maxResidueClears {
		b.needClear = true
	}
}

// resetSlot clears only the slot state, not the KV (used after a full clear).
func (b *yzmaBackend) resetSlot(sl *yzmSlot) {
	sl.busy = false
	sl.req = nil
	sl.ready = false
	sl.gen = 0
	sl.pos = 0
	sl.promptTokens = 0
	sl.promptCells = 0
	sl.batchIdx = -1
	sl.out.Reset()
}

// recoverKV handles KV exhaustion (llama_decode rc=1, or mtmd rc=1 during prefill): first
// drop requests that have used up their restarts (hand them to the rescue context for an
// exclusive re-run; if rescue is unavailable, return them as a partial success so they do
// not repeatedly clear the whole cache and drag down the rest of the batch), then clear the
// whole block for the rest (plus extra) and requeue them. The caller should try kvIsolate
// first (isolating only the truly non-fitting one); only when isolation is inconclusive
// does it get here.
//
// Returns the requests that need requeuing; ok=false means there are no requests to
// requeue, and the caller just continues scheduling (a full clear is arranged when needed).
//
// Why clear the whole block instead of reclaiming per sequence: on failure it is no longer
// clear which sequence lacks cells, and per-sequence reclaim is exactly the suspect step
// (residual/fragmentation); in-flight sequences must be re-run anyway, so clearing them
// together is cleanest. After clearing, each sequence's budget is still perSeq, whose sum
// does not exceed ctx-reserve, so the restart itself will not overflow the cache again.
func (b *yzmaBackend) recoverKV(extra *batchReq) ([]*batchReq, bool) {
	b.kvIsolations = 0
	var reqs []*batchReq
	if extra != nil {
		reqs = append(reqs, extra)
	}
	for _, sl := range b.slots {
		if sl.busy && sl.req != nil {
			reqs = append(reqs, sl.req)
		}
	}
	var retry []*batchReq
	for _, req := range reqs {
		if req.restarts < maxSlotRestarts && !req.stuck {
			retry = append(retry, req)
			continue
		}
		// The main context can do nothing more for this request (the same position will
		// surely rc=1 again): hand it to the rescue context for an exclusive re-run to
		// preserve the content; degrade only if rescue is unavailable.
		b.handOff(req, "kv cache exhausted beyond restarts")
	}
	if len(retry) == 0 {
		b.needClear = true
		return nil, false
	}
	if err := llama.MemoryClear(b.mem, true); err != nil {
		b.log.Warn("kv clear after exhaustion failed", "error", err)
		for _, req := range retry {
			b.handOff(req, "kv cache clear failed")
		}
		b.needClear = true
		return nil, false
	}
	b.needClear = false
	for _, req := range retry {
		req.restarts++
		b.log.Warn("kv cache exhausted; cleared cache and re-queued request",
			"task", req.task.String(), "restart", req.restarts,
			"max_restarts", maxSlotRestarts)
	}
	for _, sl := range b.slots {
		if sl.busy {
			b.resetSlot(sl)
		}
	}
	return retry, true
}

// failAll ends all active sequences with the same error (decode failure, backend closed).
func (b *yzmaBackend) failAll(err error) {
	for _, sl := range b.slots {
		if sl.busy {
			b.finish(sl, "", err)
		}
	}
}

// dropSeq removes only the KV cells occupied by this sequence; if the model cannot reclaim
// per sequence (recurrent/hybrid-state architectures), mark a full clear to be done once
// all sequences are idle.
func (b *yzmaBackend) dropSeq(seq llama.SeqId) {
	ok, err := llama.MemorySeqRm(b.mem, seq, 0, -1)
	if err != nil {
		b.log.Warn("kv seq remove failed", "seq", int(seq), "error", err)
		b.needClear = true
		return
	}
	if !ok {
		b.needClear = true
	}
}

func (b *yzmaBackend) freeSlot() *yzmSlot {
	for _, sl := range b.slots {
		if !sl.busy {
			return sl
		}
	}
	return nil
}

func (b *yzmaBackend) activeSlots() int {
	n := 0
	for _, sl := range b.slots {
		if sl.busy {
			n++
		}
	}
	return n
}

// chunksCells returns the number of **KV cells** this batch of input chunks actually
// occupies.
//
// mtmd's n_pos (`mtmd_input_chunk_get_n_pos`) cannot be used as the cell count: for M-RoPE
// models (the Qwen2.5-VL family) an image's n_pos is `max(nx, ny)` (the time dimension
// counts only once), while each image embedding occupies one cell in the KV, actually
// `nx*ny` — a 37×23 crop has n_pos of only 37 but 851 cells. The difference was silently
// handed out of the "generation budget", so the request inevitably hit rc=1 (NoKvSlot)
// mid-sequence while positions/logs still looked far from the budget.
//
// The image token count uses `InputChunkGetNTokens` (= number of image embeddings = number
// of cells); the text token count is likewise its `n_tokens`.
func chunksCells(chunks mtmd.InputChunks) int {
	n := 0
	size := mtmd.InputChunksSize(chunks)
	for i := uint64(0); i < size; i++ {
		n += int(mtmd.InputChunkGetNTokens(mtmd.InputChunksGet(chunks, i)))
	}
	return n
}

// genBudget is how many tokens can still be generated after prefill: the per-sequence
// budget minus the cells actually used by prefill, further capped by max_tokens. Never negative.
func genBudget(perSeq, promptCells, maxTok int) int {
	n := perSeq - promptCells
	if maxTok > 0 && n > maxTok {
		n = maxTok
	}
	if n < 0 {
		n = 0
	}
	return n
}
