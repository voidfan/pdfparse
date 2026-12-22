//go:build llamacpp

// yzma_backend.go — the real inference backend: hybridgroup/yzma (purego FFI runtime
// loading the llama.cpp shared library) + mtmd multimodal, supporting the Qwen2.5-VL
// architecture of MinerU2.5.
//
// Internally the backend is a "multi-sequence scheduler": each recognition request is
// assigned a sequence in the llama context (seq id = slot index), prefill is completed
// independently for each, and in the decode phase the next token of every active
// sequence is packed into the same llama_batch decode — weight reads are amortized across
// requests, the most effective speedup when a 1.2B model's decode is bandwidth-limited.
//
// Building requires -tags llamacpp; running requires the llama.cpp shared library
// (libllama/libggml*, either downloaded prebuilt by yzma install or built locally via
// make setup), with the path given via Options.LibDir or the YZMA_LIB environment variable.
package infer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hybridgroup/yzma/pkg/llama"
	"github.com/hybridgroup/yzma/pkg/mtmd"

	"mineru/server/internal/prompt"
)

// maxSlots is the upper bound on n_seq_max: more yields no benefit (decode is already saturated on a single GPU).
const maxSlots = 8

// kvReserve is the number of KV cells reserved beyond each sequence's budget, leaving headroom for contiguous allocation/fragmentation.
const kvReserve = 512

type yzmaBackend struct {
	model    llama.Model
	lctx     llama.Context
	mem      llama.Memory
	mtmdCtx  mtmd.Context
	vocab    llama.Vocab
	template string

	slots  []*yzmSlot // one llama sequence per slot, seq id = slot index
	nBatch int32
	maxTok int
	perSeq int // context available per sequence (ctx_size / slots)
	ctxSz  int // effective n_ctx of the main context (the rescue context reuses it by default)
	temp   float32

	// Rescue context: the main context splits n_ctx by slots, so a single request's
	// physical limit is only ctx_size/slots (llama: n_ctx_seq = n_ctx / n_seq_max).
	// Requests needing more generation than this limit hit rc=1 at the same position no
	// matter how many times the main path restarts. They are re-run exclusively once in a
	// second context with n_seq_max=1 (n_ctx_seq = the whole ctx_size).
	// Lazily created: rescue == nil && rescueErr == nil means it has not been created yet.
	rescueOn      bool
	rescueCtxSize int
	rescueMaxTok  int
	rescueParams  llama.ContextParams // main context params (NSeqMax is changed when creating the rescue context)
	rescue        *rescueState
	rescueErr     error
	rescueMu      sync.Mutex // serializes creation and use of the rescue context (llama calls are not concurrent)
	rescueQ       chan *batchReq
	rescueDone    chan struct{}

	// mtmdMu serializes use of the mtmd context: the vision encoder holds its own
	// compute buffers, so mtmd.Tokenize / HelperEvalChunks must not be called
	// concurrently with the main scheduler.
	mtmdMu sync.Mutex

	reqCh     chan *batchReq
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	needClear bool // when the model cannot reclaim KV per sequence, clear the whole block once all are idle
	residue   int  // count of times cells remain after seq_rm (diagnostic)
	kvUnified bool // all sequences share one KV block (diagnostic)
	canShift  bool // whether KV supports shifting (diagnostic)
	// kvIsolations is the number of sequences already isolated out of the current KV
	// failure (see kvIsolate); reset to zero after a successful decode.
	kvIsolations int
	log          *slog.Logger

	// Inference health heartbeat: Health checks not only whether handles are loaded, but also whether recent inference keeps failing.
	lastOK     atomic.Int64 // UnixNano of last successful (or partial) inference
	failStreak atomic.Int32
	lastErr    atomic.Value // string
}

func newYzma(opts Options) (InferenceBackend, error) {
	if opts.ModelPath == "" || opts.MMProjPath == "" {
		return nil, errors.New("infer/yzma: model.path and model.mmproj are required")
	}
	slots := opts.Slots
	if slots < 1 {
		slots = 1
	}
	if slots > maxSlots {
		slots = maxSlots
	}
	if err := llama.Load(opts.LibDir); err != nil {
		return nil, fmt.Errorf("infer/yzma: load llama library (set model.lib_dir or YZMA_LIB): %w", err)
	}
	if err := mtmd.Load(opts.LibDir); err != nil {
		return nil, fmt.Errorf("infer/yzma: load mtmd library: %w", err)
	}
	llama.LogSet(llama.LogSilent())
	mtmd.LogSet(llama.LogSilent())
	// For diagnostics: enable llama.cpp's own logging (KV layout, the specific reason no slot is found).
	if opts.LLAMALog {
		llama.LogSet(llama.LogNormal)
	}
	if err := llama.Init(); err != nil {
		return nil, fmt.Errorf("infer/yzma: init llama: %w", err)
	}

	b := &yzmaBackend{maxTok: opts.MaxTokens, log: slog.Default(),
		reqCh: make(chan *batchReq, 2*slots), stop: make(chan struct{}), done: make(chan struct{})}
	if b.maxTok <= 0 {
		b.maxTok = 8192
	}

	mp := llama.ModelDefaultParams()
	mp.NGpuLayers = int32(opts.NGPU)
	model, err := llama.ModelLoadFromFile(opts.ModelPath, mp)
	if err != nil {
		return nil, fmt.Errorf("infer/yzma: load model %s: %w", opts.ModelPath, err)
	}
	b.model = model

	cp := llama.ContextDefaultParams()
	if opts.NumCtx > 0 {
		cp.NCtx = uint32(opts.NumCtx)
	}
	// Multi-sequence: KV cache cells are partitioned by seq id, so n_seq_max must be >= the number of slots.
	cp.NSeqMax = uint32(slots)
	// Each sequence owns its own KV (kv_unified=false). Our budget assumes
	// "ctx_size/slots belongs to one sequence"; with a shared KV block this premise does
	// not hold: multiple sequences contend for the same stretch of cells, llama_decode
	// returns 1 (NoKvSlot), and since allocation advances from the ring head, one long
	// sequence's cells fragment the space ahead of the head.
	if opts.KVUnified {
		cp.KVUnified = 1
	} else {
		cp.KVUnified = 0
	}
	// n_ubatch is the physical batch size: the most prompt/vision tokens a single
	// llama_decode processes. The default 512 requires batched prefill for a page image
	// with ~1.4k vision tokens; increasing it enables longer contiguous computation.
	// Also raise n_batch to be no lower than n_ubatch (a llama.cpp requirement).
	if opts.UBatch > 0 {
		ub := uint32(opts.UBatch)
		if ub > cp.NBatch {
			cp.NBatch = ub
		}
		cp.NUbatch = ub
	}
	switch strings.ToLower(strings.TrimSpace(opts.FlashAttn)) {
	case "", "auto":
		cp.FlashAttentionType = llama.FlashAttentionTypeAuto
	case "on", "true", "enabled":
		cp.FlashAttentionType = llama.FlashAttentionTypeEnabled
	case "off", "false", "disabled":
		cp.FlashAttentionType = llama.FlashAttentionTypeDisabled
	default:
		return nil, fmt.Errorf("infer/yzma: invalid flash_attn %q (want auto|on|off)", opts.FlashAttn)
	}
	b.nBatch = int32(cp.NBatch)
	if opts.Threads > 0 {
		cp.NThreads = int32(opts.Threads)
		cp.NThreadsBatch = int32(opts.Threads)
	}
	// The rescue context uses the same params, only changing NSeqMax to 1 (see ensureRescue).
	// Its max_tokens is not limited by perSeq: the whole ctx_size of the rescue context is its budget.
	b.rescueParams = cp
	b.rescueOn = opts.Rescue
	b.rescueCtxSize = opts.RescueCtx
	b.rescueMaxTok = opts.MaxTokens
	if b.rescueMaxTok <= 0 {
		b.rescueMaxTok = 8192
	}
	b.temp = opts.Temp
	lctx, err := llama.InitFromModel(model, cp)
	if err != nil {
		b.release()
		return nil, fmt.Errorf("infer/yzma: init context: %w", err)
	}
	b.lctx = lctx
	b.vocab = llama.ModelGetVocab(model)
	mem, err := llama.GetMemory(lctx)
	if err != nil {
		b.release()
		return nil, fmt.Errorf("infer/yzma: get memory: %w", err)
	}
	b.mem = mem
	b.kvUnified = opts.KVUnified
	if shift, err := llama.MemoryCanShift(mem); err == nil {
		b.canShift = shift
	}

	// Each sequence exclusively owns ctx_size/slots, so concurrent sequences do not
	// overwhelm each other's KV. A single request's generation cap is recomputed after
	// prefill as "slot budget - actual prompt length"; this is just the global upper bound.
	//
	// Use the effective context (llama.NCtx) rather than the requested value: llama.cpp may
	// adjust n_ctx; and reserve kvReserve cells — KV cells must be allocated contiguously,
	// and when 4 sequences fill the ctx, llama_decode returns 1 (NoKvSlot) and the whole
	// task is wasted.
	actualCtx := int(llama.NCtx(lctx))
	if actualCtx <= 0 {
		actualCtx = int(cp.NCtx)
	}
	b.ctxSz = actualCtx
	b.perSeq = (actualCtx - kvReserve) / slots
	// With kv_unified=false llama.cpp splits ctx by sequence: n_ctx_seq = n_ctx /
	// n_seq_max (llama-context.cpp). This is the **physical** limit for a single request:
	// any generation budget beyond it is useless, llama_decode returns 1 (NoKvSlot).
	// Take the smaller of the two.
	nCtxSeq := int(llama.NCtxSeq(lctx))
	if nCtxSeq > 0 && nCtxSeq < b.perSeq {
		b.perSeq = nCtxSeq
	}
	if b.perSeq < 256 {
		b.release()
		return nil, fmt.Errorf("infer/yzma: ctx_size %d / %d sequences leaves %d tokens per sequence (need >= 256)",
			actualCtx, slots, b.perSeq)
	}
	if b.maxTok > b.perSeq {
		b.maxTok = b.perSeq
	}

	sp := llama.DefaultSamplerParams()
	sp.Temp = opts.Temp
	for i := 0; i < slots; i++ {
		b.slots = append(b.slots, &yzmSlot{
			seq:     llama.SeqId(i),
			sampler: llama.NewSampler(model, llama.DefaultSamplers, sp),
		})
	}

	mcp := mtmd.ContextParamsDefault()
	mcp.UseGPU = opts.NGPU > 0
	if opts.Threads > 0 {
		mcp.Threads = int32(opts.Threads)
	}
	mtmdCtx, err := mtmd.InitFromFile(opts.MMProjPath, model, mcp)
	if err != nil {
		b.release()
		return nil, fmt.Errorf("infer/yzma: load mmproj %s: %w", opts.MMProjPath, err)
	}
	b.mtmdCtx = mtmdCtx
	b.template = llama.ModelChatTemplate(model, "")

	if b.rescueOn {
		b.rescueQ = make(chan *batchReq, slots)
		b.rescueDone = make(chan struct{})
		go b.rescueLoop()
	}
	go b.run()

	b.log.Info("yzma backend ready",
		"model", opts.ModelPath, "mmproj", opts.MMProjPath,
		"ngl", opts.NGPU, "threads", opts.Threads, "ctx", actualCtx,
		"n_seq_max", int(llama.NSeqMax(lctx)), "per_seq_ctx", b.perSeq, "n_ctx_seq", nCtxSeq,
		"max_tokens", b.maxTok,
		"n_batch", cp.NBatch, "n_ubatch", cp.NUbatch, "flash_attn", cp.FlashAttentionType,
		"kv_unified", b.kvUnified, "kv_can_shift", b.canShift,
		"rescue", b.rescueOn, "rescue_ctx", b.rescueCtxSize)
	if b.perSeq < 2048 {
		b.log.Warn("per-sequence context budget is small; layout detection may be rejected",
			"per_seq_ctx", b.perSeq, "prompt_reserve", opts.PromptReserve,
			"hint", "increase model.ctx_size or lower model.n_batch_slots")
	}
	return b, nil
}

// Recognize submits a recognition request; the scheduler assigns a sequence and decodes it batched with other requests.
func (b *yzmaBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (out string, err error) {
	defer func() {
		switch {
		case err == nil || errors.Is(err, ErrPartialOutput):
			b.failStreak.Store(0)
			b.lastOK.Store(time.Now().UnixNano())
			b.lastErr.Store("")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			// Client cancellation / page timeout is not a backend health issue.
		default:
			b.failStreak.Add(1)
			b.lastErr.Store(err.Error())
		}
	}()
	if !task.Valid() {
		return "", fmt.Errorf("infer/yzma: invalid task %d", int(task))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Pixel conversion happens in the caller's goroutine and does not occupy the scheduling loop (otherwise it would block decoding of other sequences).
	w, h, rgb := toRGB(img)
	if len(rgb) == 0 {
		return "", errors.New("infer/yzma: empty image")
	}

	req := &batchReq{
		ctx: ctx, task: task, w: w, h: h, rgb: rgb,
		resp: make(chan batchResp, 1),
	}
	select {
	case b.reqCh <- req:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-b.stop:
		return "", errBackendClosed
	}
	select {
	case r := <-req.resp:
		return r.out, r.err
	case <-ctx.Done():
		// The scheduler reclaims the sequence once it sees the ctx canceled; resp is buffered, so nothing leaks.
		return "", ctx.Err()
	case <-b.stop:
		return "", errBackendClosed
	}
}

func (b *yzmaBackend) Health() error {
	if b.model == 0 || b.mtmdCtx == 0 {
		return errors.New("infer/yzma: model not loaded")
	}
	// Consecutive failures with no success in the last 5 minutes: treat the inference
	// backend as hung/OOM, make /health return 503, and let the deployment layer restart
	// it. Sporadic failures (with a recent success) do not trigger.
	if b.failStreak.Load() >= 3 {
		last := b.lastOK.Load()
		if last == 0 || time.Since(time.Unix(0, last)) > 5*time.Minute {
			msg, _ := b.lastErr.Load().(string)
			return fmt.Errorf("infer/yzma: %d consecutive inference failures: %s", b.failStreak.Load(), msg)
		}
	}
	return nil
}

func (b *yzmaBackend) Close() error {
	b.closeOnce.Do(func() {
		close(b.stop)
		<-b.done // wait for the scheduling loop to exit so nobody touches llama handles afterward
		if b.rescueOn {
			<-b.rescueDone // the rescue loop must exit first too (it may also be using llama)
		}
		b.release()
	})
	return nil
}

func (b *yzmaBackend) release() {
	b.rescue.free()
	b.rescue = nil
	for _, sl := range b.slots {
		if sl.sampler != 0 {
			llama.SamplerFree(sl.sampler)
			sl.sampler = 0
		}
	}
	b.slots = nil
	if b.mtmdCtx != 0 {
		_ = mtmd.Free(b.mtmdCtx)
		b.mtmdCtx = 0
	}
	if b.lctx != 0 {
		_ = llama.Free(b.lctx)
		b.lctx = 0
	}
	b.releaseModel()
}

func (b *yzmaBackend) releaseModel() {
	if b.model != 0 {
		_ = llama.ModelFree(b.model)
		b.model = 0
	}
	llama.Close()
}
