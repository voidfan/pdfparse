//go:build llamacpp

// yzma_rescue.go — 救援上下文（dedicated rescue context）。
//
// 主上下文是一个多序列合批器：llama.cpp 在 kv_unified=false 下把 n_ctx 按
// n_seq_max 切成互不相通的几段（n_ctx_seq = n_ctx / n_seq_max）。所以一条请求
// 在主上下文里的物理上限只有 ctx_size/slots —— 需要的生成量超过它的请求，
// 重启多少次都会在同一个位置撞上 rc=1（NoKvSlot），内容只能被截断。
//
// 这里维护第二个上下文：同一份模型权重、n_seq_max=1、n_ctx_seq 是整段
// ctx_size，给这类请求独占重跑一次。它懒创建（第一次真的需要时才分配，多占
// 约 ctx_size 份 KV），串行使用，失败时退回「有损成功」——绝不比不救援更差。
package infer

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/hybridgroup/yzma/pkg/llama"
	"github.com/hybridgroup/yzma/pkg/mtmd"
)

// rescueSeq 是救援上下文里唯一的序列 id。
const rescueSeq llama.SeqId = 0

const (
	// minRescueWindow 是「还值得开一次救援」的最小剩余时间（请求 ctx 带页级
	// deadline）。救援要从零前填再生成一遍，剩余太少只会白占时间。
	minRescueWindow = 15 * time.Second
	// rescueGrace 是救援在 deadline 前留出的收尾时间：宁可交回半截（有损成功），
	// 也不能让页超时 —— 页超时会让整份文档失败。
	rescueGrace = 2 * time.Second
)

// errRescueDeadline 表示救援因为页级 deadline 临近而主动收尾。
var errRescueDeadline = errors.New("infer/yzma: rescue deadline reached")

// rescueState 是救援上下文及其解码状态。救援上下文只服务一条请求，
// 因此不需要调度器那套槽位/合批逻辑。
type rescueState struct {
	lctx    llama.Context
	mem     llama.Memory
	sampler llama.Sampler
	batch   llama.Batch
	batchOK bool
	perSeq  int   // 单条序列可用的位置数（= 整段 ctx_size - 预留）
	nBatch  int32 // 前填时的逻辑批大小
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

// ensureRescue 懒创建救援上下文。创建失败只记录一次：失败几乎都是内存不够，
// 每条请求都重试一次分配只会把主路径拖垮。
func (b *yzmaBackend) ensureRescue() (*rescueState, error) {
	if b.rescue != nil {
		return b.rescue, nil
	}
	if b.rescueErr != nil {
		return nil, b.rescueErr
	}

	cp := b.rescueParams
	cp.NSeqMax = 1   // 独占：n_ctx_seq = n_ctx
	cp.KVUnified = 0 // 与主上下文保持一致
	switch {
	case b.rescueCtxSize > 0:
		cp.NCtx = uint32(b.rescueCtxSize)
	case b.ctxSz > 0:
		// 默认沿用主上下文实际生效的 n_ctx（llama.cpp 可能调整过请求值）。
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

// rescueLoop 串行执行救援请求。救援独占整段上下文，所以不并发。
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

// rescueRun 在救援上下文里跑一条请求，并把结果交回（错误一律降级为有损成功）。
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
		// 救援跑满预算（输出本身就极长）：内容比主路径多就交救援的，仍按有损成功。
		best := out
		if len(req.partial) > len(best) {
			best = req.partial
		}
		answer(req, best, ErrPartialOutput)
	case req.ctx.Err() != nil:
		answer(req, "", req.ctx.Err())
	default:
		// 救援也失败：交回内容更完整的那一份（主上下文的半截 / 救援的半截），
		// 按「有损成功」处理，让调用方保留内容继续往下走。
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

// rescueEval 在救援上下文里从零重跑一次识别。救援上下文 n_seq_max=1，
// 单条请求的预算是整段 ctx_size（而不是 ctx_size/slots）。
func (b *yzmaBackend) rescueEval(req *batchReq) (string, error) {
	r, err := b.ensureRescue()
	if err != nil {
		return "", err
	}
	// 排队期间 deadline 可能已经逼近：不值得再花一次前填。
	if dl, ok := req.ctx.Deadline(); ok && time.Until(dl) < minRescueWindow {
		return "", errRescueDeadline
	}

	chunks, bitmap, err := b.buildChunks(req)
	if err != nil {
		return "", err
	}
	defer mtmd.InputChunksFree(chunks)
	defer mtmd.BitmapFree(bitmap)

	// 预算按 KV cell 数算（图像是 nx*ny，不是 mtmd 报的 max(nx,ny)），见 chunksCells。
	cells := chunksCells(chunks)
	if cells >= r.perSeq {
		return "", fmt.Errorf("infer/yzma: rescue prompt needs %d kv cells, over the rescue budget %d", cells, r.perSeq)
	}
	// 独占一条序列：每次重跑前整块清空，不用担心残留污染。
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
			// 同上：按有损成功交回，让 pipeline 给该页打截断告警，而不是当成完整输出。
			b.log.Warn("rescue output truncated at rescue budget",
				"task", req.task.String(), "prompt_tokens", promptTokens, "prompt_cells", cells,
				"max_tokens", maxGen)
			return out.String(), ErrPartialOutput
		}
		if err := req.ctx.Err(); err != nil {
			return out.String(), err
		}
		// 页级 deadline 临近：主动收尾成交回半截，避免把整页（乃至整份文档）
		// 拖进超时。
		if dl, ok := req.ctx.Deadline(); ok && time.Until(dl) < rescueGrace {
			return out.String(), errRescueDeadline
		}
		// 关停时尽快退出：Close 要等这个循环结束才能释放 llama 句柄。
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
