//go:build llamacpp

// yzma_batch.go — 多序列合批调度器。
//
// 单条 llama_decode 只解码一个 token 时，1.2B 模型的耗时几乎全花在权重读取上，
// 算力是空闲的。这里把多个待识别请求（同一页的不同块，或不同页的请求）分配到
// 不同序列：前填各自完成，之后每一步把所有活跃序列的下一个 token 打进同一个
// llama_batch 一起解码，权重读取被多请求摊薄。
//
// 约束：ctx_size 被均分为 slots 份，每条序列只能用到 perSeq；
// 请求的 prompt 超过预算会被直接拒绝（而不是静默截断 prompt）。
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

// batchWindow 是调度器拿到首个请求后，再等多久以凑满一批（毫秒级，
// 相对单次识别几百毫秒可以忽略）。
const batchWindow = 2 * time.Millisecond

// maxSlotRestarts 是同一条序列在一次识别里因 KV 耗尽被重启的次数上限。
// 整块清空后重新前填几乎总能恢复；连续失败说明是预算/配置问题，再试只是空转。
const maxSlotRestarts = 2

// maxResidueClears 是「检测到 KV 残留后主动整块清空」的最大次数。只允许
// 几次是为了防止检测口径不符时每个请求都触发一次清空（那样吞吐会塌）。
const maxResidueClears = 2

// maxKVIsolations 是一次 KV 失败里最多摘掉几条序列：摘掉一条后原样重试，仍
// 失败再摘下一条。上限很小，因为「整块 cache 真的满了」应该走清空重排，而不是
// 把每条在途请求都推给救援上下文（救援是串行独占，每条都要从零重跑）。
const maxKVIsolations = 2

var errBackendClosed = errors.New("infer/yzma: backend closed")

// kvSlotError 表示 llama 找不到足够的 KV cell（rc=1，NoKvSlot），可能出现在
// 解码（llama_decode）或前填（mtmd helper eval）阶段。这类失败可以靠
// 「清空整个 cache + 重新前填在途请求」恢复，不必让任务失败。
type kvSlotError struct {
	stage string // decode | prefill
	rc    int32
}

func (e kvSlotError) Error() string {
	return fmt.Sprintf("infer/yzma: %s failed rc=%d", e.stage, e.rc)
}

// errHandedOff 表示请求已经交给救援上下文（或已按有损成功降级）—— 结果已经
// 送出，调度器不要再回一次。
var errHandedOff = errors.New("infer/yzma: request handed off")

type batchReq struct {
	ctx  context.Context
	task prompt.Task
	w, h int
	rgb  []byte
	resp chan batchResp

	// restarts 是该请求因 KV 耗尽被重启的次数，超过 maxSlotRestarts 就降级。
	restarts int
	// stuck 表示清空缓存后又在完全相同的位置（prompt + 已生成 token 数）撞上
	// KV 耗尽：说明是这条请求本身放不下，而不是缓存脏，再重启只是把同一段生成
	// 重跑一遍（可能上百秒），直接降级。
	stuck bool
	// failSeen/failPrompt/failPos 记录上一次 KV 耗尽时的位置，用于判断 stuck。
	failSeen            bool
	failPrompt, failPos int

	// partial 是主上下文里已经生成的内容。请求被交给救援上下文重跑时先存下来：
	// 救援也失败（或队列放不下）时按「有损成功」交回它，不会比不救援更差。
	partial string
}

type batchResp struct {
	out string
	err error
}

// yzmSlot 是一条 llama 序列及其解码状态。
type yzmSlot struct {
	seq     llama.SeqId
	sampler llama.Sampler

	busy   bool
	req    *batchReq
	out    bytes.Buffer
	token  llama.Token
	ready  bool      // token 待解码
	pos    llama.Pos // 下一个待解码 token 的位置
	gen    int       // 已生成的 token 数
	maxGen int

	// batchPos 是 token 在本次 decode 里写入的位置。位置只在 decode 成功后才推进
	// （见 decodeStep）：失败时如果已经推进，重试就会在 KV 里留一个空洞，后续
	// 注意力会读到错位的历史。
	batchPos llama.Pos

	batchIdx int32 // 本次 decode 中的下标，-1 表示未参与

	start        time.Time
	promptTokens int // 前填占用的**位置**数（M-RoPE 下图像只算 max(nx,ny)）
	promptCells  int // 前填占用的 **KV cell** 数（图像算 nx*ny）—— 预算按它算
	prefillMS    int64
}

// run 是唯一的 llama 调用者：收请求 → 分配槽位并前填 → 合批解码一步，循环往复。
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
			// 关停时把还在队列里的请求一并答掉，避免调用方干等。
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

		// 1) 收集请求：空闲时阻塞等首个请求并开攒批窗口，否则只做非阻塞排空。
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

		// 2) 无法按序列回收 KV 的模型：等所有序列空闲后、收编新请求之前整块清一次，
		//    否则残留的 KV cell 会污染新序列的注意力。
		if b.needClear && b.activeSlots() == 0 {
			if err := llama.MemoryClear(b.mem, true); err != nil {
				b.log.Warn("kv clear failed", "error", err)
			}
			b.needClear = false
		}

		// 3) 收编：空槽 + 未取消的请求 → 前填。needClear 未清掉时不收编，
		//    等在途序列全部结束再统一清空。
		for !b.needClear && len(pending) > 0 {
			req := pending[0]
			if err := req.ctx.Err(); err != nil {
				pending = pending[1:]
				req.resp <- batchResp{err: err}
				continue
			}
			sl := b.freeSlot()
			if sl == nil {
				break // 槽位已满，剩下的下一轮再收
			}
			pending = pending[1:]
			if err := b.prefill(sl, req, piece); err != nil {
				b.releaseSlot(sl)
				if errors.Is(err, errHandedOff) {
					// prefill 里已经交给救援/降级：结果已送出，别再回一次。
					continue
				}
				var kvErr kvSlotError
				if errors.As(err, &kvErr) {
					// 前填阶段就撞上 KV 耗尽：整块清空后重排（extra=本条请求）。
					// 本条请求的重启次数用尽时，recoverKV 已经把它降级交回。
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
				// 先做故障隔离：整批失败通常只有一条序列放不下，把那条摘出去
				// 后原样重试，被连累的序列保住已经生成的 token（也不必重新做
				// 视觉编码）。隔离拿不出结论时再整块清空重排。
				if b.kvIsolate() {
					continue
				}
				// 在途请求整批清空缓存后重新前填（剩下的先排队）；
				// 重启次数用尽的请求由 recoverKV 降级交回，不再连累同批。
				if reqs, ok := b.recoverKV(nil); ok {
					pending = append(reqs, pending...)
				}
				continue
			}
			b.failAll(err)
		}
	}
}

// blameKV 在若干在途序列的当前位置（pos，与候选顺序一致）里挑出最可能
// 「自己放不下」的那一条：位置最靠前的那条。
//
// 判定依据两条，任一成立就认为是它：
//   - nearBudget：位置已到每序列预算的 3/4 —— 纯预算问题，重试不可能成功；
//   - outlier：位置 ≥ 次大者的两倍（留 64 的常数余量）—— 一条异常长的输出
//     把同批其它正常请求连累了。
//
// 两条都不成立时说明看不出哪条有问题（更像整块 cache 的问题），ok=false，
// 调用方应清空 cache 重排，而不是把在途请求一条条推给救援。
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

// kvIsolate 处理「整个 batch 因为 KV 放不下而 rc=1」：rc=1 是**整批**失败
// （llama.cpp 在 prepare 阶段就放弃了这一批），但通常只有一条序列是真的没地方
// 放 —— 输出长得离谱的那条；其它序列只是被连累。这里把最可疑的那条交给救援
// 上下文（或降级）并释放它的槽位，其余序列原地继续：不必清空 cache、不必重新
// 前填（含视觉编码）、也不必重跑已经生成的 token。
//
// 返回 true 表示已经摘掉一条，调用方应原样重试这一次 decode。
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

// secondPos 返回第二大的位置（用于日志：判断是不是"一条独大"）。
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

// degrade 按"有损成功"交回一个请求：在槽里的连同已经生成的内容一起结束；
// 不在槽里的（前填阶段就失败、或已经交给救援）交回 req.partial。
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

// handOff 把主上下文放不下的请求交给救援上下文独占重跑（未开启救援时直接
// 降级）。主上下文里它的槽位与 KV 一并回收：救援是「从零重跑」，保留槽位只会
// 让它在同一处再次 rc=1，并把同批其它请求一起拖下水。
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
	// 剩余时间太短就不救援：救援要从零前填再重新生成，赶不及的话不但救不回
	// 内容，还会跨过页级 deadline —— 页超时是整份文档的致命错误，有损成功
	// 比整单失败好。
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
		// 救援很慢（独占整段上下文），队列满时不阻塞调度循环。
		b.log.Warn("rescue queue is full; returning partial output instead",
			"reason", reason, "task", req.task.String())
		b.degrade(req)
	}
}

// answer 交回结果；resp 有一格缓冲，调用方可能已因超时/取消返回，不必阻塞。
func answer(req *batchReq, out string, err error) {
	select {
	case req.resp <- batchResp{out: out, err: err}:
	default:
	}
}

// drain 收取排队请求，直到攒满槽位或窗口结束；window<=0 表示只做非阻塞排空。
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

// prefill 为请求做一次前填（含视觉编码），并采样出首个 token。
func (b *yzmaBackend) prefill(sl *yzmSlot, req *batchReq, piece []byte) error {
	chunks, bitmap, err := b.buildChunks(req)
	if err != nil {
		return err
	}
	defer mtmd.InputChunksFree(chunks)
	defer mtmd.BitmapFree(bitmap)

	// 预算按 **KV cell 数** 算，不是按 mtmd 报的 n_pos（见 chunksCells）。
	cells := chunksCells(chunks)
	if cells >= b.perSeq {
		// 这条 prompt 本身在「按槽切开的 KV」里就放不下（大图 + M-RoPE 下
		// 图像占 nx*ny 个 cell）：主上下文重试多少次都一样。救援上下文的
		// n_ctx_seq 是整段 ctx_size，通常装得下 —— 交给它，而不是让块内容
		// 变成空。救援不可用时 handOff 会直接按有损成功交回。
		b.handOff(req, fmt.Sprintf("prompt needs %d kv cells, over the per-sequence budget %d", cells, b.perSeq))
		return errHandedOff
	}

	// 槽位可能被上一轮请求用过：先清掉该序列的 KV（只动自己，不影响其它序列）。
	b.dropSeq(sl.seq)

	start := time.Now()
	var nPast llama.Pos
	if rc := b.evalChunks(b.lctx, chunks, sl.seq, b.nBatch, &nPast); rc != 0 {
		b.dropSeq(sl.seq)
		if rc == 1 {
			// 前填要的 cell 放不下：交给调度器清空 cache 后重排。
			return kvSlotError{stage: "prefill", rc: 1}
		}
		return fmt.Errorf("infer/yzma: eval chunks failed rc=%d", rc)
	}
	prefill := time.Since(start)
	// nPast 是**位置**（M-RoPE 下图像只推进 max(nx,ny)），生成时从它接着往后排；
	// 预算扣的是 cell 数，两者不能混。（历史 bug：用 nPast 当 cell 数算生成预算，
	// 图像请求因此多算了成百上千个 cell，必然在序列中段撞上 rc=1。）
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

	// 前填的最后一次 decode 带 logits_last，idx=-1 即最后一个 token 的位置。
	b.advance(sl, llama.SamplerSample(sl.sampler, b.lctx, -1), piece)
	return nil
}

// buildChunks 把请求编码成 mtmd 输入块（模板文本 + 图像）。调用方负责
// InputChunksFree(chunks) 与 BitmapFree(bitmap)，且 bitmap 必须活到
// HelperEvalChunks 结束（图像块在 eval 时才会真正读取它）。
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

// evalChunks 前填一组输入块。mtmd 上下文（视觉编码器）不能并发使用：
// 主调度器与救援上下文都从这里进出，由 mtmdMu 串行化。
func (b *yzmaBackend) evalChunks(lctx llama.Context, chunks mtmd.InputChunks, seq llama.SeqId, nBatch int32, nPast *llama.Pos) int32 {
	b.mtmdMu.Lock()
	defer b.mtmdMu.Unlock()
	return mtmd.HelperEvalChunks(b.mtmdCtx, lctx, chunks, 0, seq, nBatch, true, nPast)
}

// decodeStep 把各活跃序列的待解码 token 合成一个 batch 解码一次，
// 再按各序列自己的采样器采样下一个 token。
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
		// rc=1 (NoKvSlot)：KV cache 找不到足够的 cell。记下各序列的占用，
		// 便于判断是整块占满还是碎片导致的连续分配失败。注意这是**整批**失败：
		// 只要有一条序列没地方放，同一批里其它序列的 token 也没被解码。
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
			// pos_max 是该序列在 KV 里的最高位置（占用上限的最好近似）：它远小于
			// per_seq 却仍然 rc=1，说明问题不在这一条自己，而在整块 cache。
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
		// 解码成功才推进位置：失败时 sl.pos 仍停在这个待解码 token 上，重试
		// （见 kvIsolate）会把同一个 token 放回同一个位置，KV 里不会出现空洞。
		sl.pos = sl.batchPos + 1
		b.advance(sl, llama.SamplerSample(sl.sampler, b.lctx, sl.batchIdx), piece)
	}
	b.kvIsolations = 0
	return nil
}

// advance 处理一个采样结果：写入输出、判断是否结束，或排入下一步解码。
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
		// 这里**不**转救援：生成顶到每序列预算说明这条输出本身就极长，在整段
		// ctx_size 里重跑只会更久，很可能跨过页级 deadline —— 而页超时会让整份
		// 文档失败。保留半截内容（+ 告警）远好过把几十页一起废掉。
		// 真需要更长的单条输出时，调大 ctx_size 或调小 n_batch_slots。
		//
		// 交回 ErrPartialOutput 而不是 nil：pipeline 会据此给该页记
		// "output truncated (backend resource limit)"，客户端才知道这段内容不完整
		// （例如只抄了一半的图表数据表）。这也避免上层再重试一次同样的截断。
		b.log.Warn("yzma output truncated at per-sequence budget",
			"seq", int(sl.seq), "task", sl.req.task.String(),
			"prompt_cells", sl.promptCells, "max_tokens", sl.maxGen, "chars", sl.out.Len())
		b.finish(sl, sl.out.String(), ErrPartialOutput)
		return
	}
	sl.token = tok
	sl.ready = true
}

// finish 交回结果并释放槽位。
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

// releaseSlot 回收槽位的 KV 与状态（不交回结果）。
func (b *yzmaBackend) releaseSlot(sl *yzmSlot) {
	// 该序列写入过的最后一个位置（dropSeq 之后必须一起消失）。
	last := int64(sl.pos) - 1
	b.dropSeq(sl.seq)
	b.checkResidue(sl.seq, last)
	b.resetSlot(sl)
}

// checkResidue 确认 seq_rm 之后该序列真的没有 cell 了。残留的 cell 会一直
// 占着 cache：累积到 ctx 用满时 llama_decode 返回 1（NoKvSlot），整个任务就
// 败在任何一个页上。前几次残留会排队在空闲时整块清空；若每次都报残留
// （说明 seq_rm 对该模型无效，或检测口径不符），就只记录不清理，
// 交由 rc=1 自愈兜底，避免每个请求都触发整块清空拖垮吞吐。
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

// resetSlot 只清槽位状态，不动 KV（整块 clear 之后用）。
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

// recoverKV 处理 KV 耗尽（llama_decode rc=1，或前填时 mtmd 返回 rc=1）：先摘掉
// 已经用尽重启次数的请求（交给救援上下文独占重跑；救援不可用时按有损成功交回，
// 避免它反复清空整块 cache 把同批其它请求一起拖下水），再把剩下的（外加 extra）
// 整块清空后重新排队。调用方应先试 kvIsolate（只摘掉真正放不下的那一条），
// 隔离给不出结论时才走到这里。
//
// 返回需要重新排队的请求；ok=false 表示没有可重排的请求，调用方只需继续
// 调度（需要时会安排一次整块清空）。
//
// 为什么要整块清而不是按序列回收：失败时已经分不清是哪条序列没有 cell，
// 而按序列回收正是怀疑出问题的一环（残留/碎片）；现在在途序列本来就要重跑，
// 一起清掉最干净。清完之后每条序列的预算仍是 perSeq，合计不超过 ctx-预留，
// 因此重启本身不会再挤爆 cache。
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
		// 主上下文对这条请求已经无能为力（同一位置必然再次 rc=1）：交给
		// 救援上下文独占重跑，保住内容；救援不可用才降级。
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

// failAll 让所有活跃序列以同一错误结束（解码失败、后端关闭）。
func (b *yzmaBackend) failAll(err error) {
	for _, sl := range b.slots {
		if sl.busy {
			b.finish(sl, "", err)
		}
	}
}

// dropSeq 只移除该序列占用的 KV cell；若模型无法按序列回收
// （递归/混合状态架构），标记整块清空，等所有序列空闲后再做。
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

// chunksCells 返回这一批输入块实际要占用的 **KV cell** 数。
//
// 不能用 mtmd 的 n_pos（`mtmd_input_chunk_get_n_pos`）当 cell 数：M-RoPE 模型
// （Qwen2.5-VL 系）下图像的 n_pos 是 `max(nx, ny)`（时间维只占一份），而每个
// 图像 embedding 在 KV 里各占一个 cell，实际是 `nx*ny` 个 —— 一张 37×23 的
// 裁剪图 n_pos 只有 37，cell 却是 851。差出来的部分从「生成预算」里凭空多给了，
// 请求因此必然在序列中段撞上 rc=1（NoKvSlot），而位置/日志看上去还离预算很远。
//
// 图像 token 数用 `InputChunkGetNTokens`（= 图像 embedding 数 = cell 数），
// 文本 token 数同样是它的 `n_tokens`。
func chunksCells(chunks mtmd.InputChunks) int {
	n := 0
	size := mtmd.InputChunksSize(chunks)
	for i := uint64(0); i < size; i++ {
		n += int(mtmd.InputChunkGetNTokens(mtmd.InputChunksGet(chunks, i)))
	}
	return n
}

// genBudget 是前填之后还能生成多少 token：每序列预算减去前填实际占用的 cell，
// 再受 max_tokens 约束。永不为负。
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
