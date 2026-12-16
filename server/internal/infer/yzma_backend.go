//go:build llamacpp

// yzma_backend.go — 真实推理后端：hybridgroup/yzma（purego FFI 运行时
// 加载 llama.cpp 共享库）+ mtmd 多模态，支持 Qwen2.5-VL 架构的 MinerU2.5。
//
// 后端内部是一个「多序列调度器」：每个待识别请求在 llama 上下文里分配一条
// 序列（seq id = 槽位下标），前填各自独立完成，解码阶段把所有活跃序列的
// 下一个 token 打进同一个 llama_batch 解码 —— 权重读取被多请求摊薄，
// 这是 1.2B 模型 decode 受带宽限制时最有效的提速手段。
//
// 构建需 -tags llamacpp；运行需 llama.cpp 共享库（libllama/libggml*，
// 由 yzma install 下载预编译版或 make setup 自编），路径经 Options.LibDir
// 或环境变量 YZMA_LIB 指定。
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

// maxSlots 是 n_seq_max 上限：再多也不会有收益（单卡上 decode 已经饱和）。
const maxSlots = 8

// kvReserve 是各序列预算之外预留的 KV cell 数，给连续分配/碎片留余量。
const kvReserve = 512

type yzmaBackend struct {
	model    llama.Model
	lctx     llama.Context
	mem      llama.Memory
	mtmdCtx  mtmd.Context
	vocab    llama.Vocab
	template string

	slots  []*yzmSlot // 每槽一条 llama 序列，seq id = 槽下标
	nBatch int32
	maxTok int
	perSeq int // 每条序列可用的上下文（ctx_size / slots）
	ctxSz  int // 主上下文实际生效的 n_ctx（救援上下文默认沿用它）
	temp   float32

	// 救援上下文：主上下文把 n_ctx 按 slots 切开，单条请求的物理上限只有
	// ctx_size/slots（llama: n_ctx_seq = n_ctx / n_seq_max）。需要的生成量超过
	// 这个上限的请求，主路径重启多少次都会在同一个位置 rc=1。这时在第二个
	// n_seq_max=1 的上下文里独占重跑一次（n_ctx_seq = 整个 ctx_size）。
	// 懒创建：rescue == nil && rescueErr == nil 表示还没创建过。
	rescueOn      bool
	rescueCtxSize int
	rescueMaxTok  int
	rescueParams  llama.ContextParams // 主上下文的参数（创建救援上下文时改 NSeqMax）
	rescue        *rescueState
	rescueErr     error
	rescueMu      sync.Mutex // 串行化救援上下文的创建与使用（llama 调用不并发）
	rescueQ       chan *batchReq
	rescueDone    chan struct{}

	// mtmdMu 串行化 mtmd 上下文的使用：视觉编码器持有自己的计算缓冲，
	// mtmd.Tokenize / HelperEvalChunks 不能与主调度器并发调用。
	mtmdMu sync.Mutex

	reqCh     chan *batchReq
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	needClear bool // 模型无法按序列回收 KV 时，等全部空闲后整块清空
	residue   int  // seq_rm 之后仍残留 cell 的次数（诊断用）
	kvUnified bool // 所有序列共用一块 KV（诊断用）
	canShift  bool // KV 是否支持移位（诊断用）
	// kvIsolations 是当前这次 KV 失败里已经摘掉的序列数（见 kvIsolate），
	// 解码成功后清零。
	kvIsolations int
	log          *slog.Logger

	// 推理健康心跳：Health 不只看句柄是否加载，还看近期是否持续失败。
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
	// 诊断用：打开 llama.cpp 自己的日志（KV 布局、找不到 slot 的具体原因）。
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
	// 多序列：KV cache 的 cell 按 seq id 划分，n_seq_max 必须 >= 槽位数。
	cp.NSeqMax = uint32(slots)
	// 每条序列独占自己的 KV（kv_unified=false）。我们的预算是「ctx_size/slots
	// 归一条序列」，共用一块 KV 时这个前提不成立：多条序列争抢同一段 cell，
	// llama_decode 会返回 1（NoKvSlot），而且分配是从环形 head 往前推进的，
	// 一条长序列的 cell 会把 head 前面的空间切碎。
	if opts.KVUnified {
		cp.KVUnified = 1
	} else {
		cp.KVUnified = 0
	}
	// n_ubatch 是物理批大小：prompt/vision token 每次 llama_decode 最多处理
	// 这么多。默认 512 对 ~1.4k 视觉 token 的版面图要分批前填，调大能吃到
	// 更长的连续计算；同时把 n_batch 抬到不低于 n_ubatch（llama.cpp 要求）。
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
	// 救援上下文用同一份参数，只把 NSeqMax 改成 1（见 ensureRescue）。
	// 它的 max_tokens 不受 perSeq 限制：救援上下文的整段 ctx_size 都是它的预算。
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

	// 每条序列独占 ctx_size/slots，保证多序列并跑时 KV 不会互相挤爆。
	// 单请求的生成上限在 prefill 后按「槽位预算 - 实际 prompt 长度」再算，
	// 这里只是全局上界。
	//
	// 用实际生效的上下文（llama.NCtx）而不是请求值：llama.cpp 可能调整 n_ctx；
	// 并预留 kvReserve 个 cell —— KV cell 需要连续分配，4 条序列把 ctx 占满时
	// llama_decode 会返回 1（NoKvSlot），整个任务就废了。
	actualCtx := int(llama.NCtx(lctx))
	if actualCtx <= 0 {
		actualCtx = int(cp.NCtx)
	}
	b.ctxSz = actualCtx
	b.perSeq = (actualCtx - kvReserve) / slots
	// llama.cpp 在 kv_unified=false 下把 ctx 按序列切开：n_ctx_seq = n_ctx /
	// n_seq_max（llama-context.cpp）。这是单条请求的**物理**上限：超过它的
	// 生成预算再多也没用，llama_decode 会返回 1（NoKvSlot）。取两者的小值。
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
		"kv_unified", b.kvUnified, "kv_can_shift", b.canShift, "defrag_thold", cp.DefragThold,
		"rescue", b.rescueOn, "rescue_ctx", b.rescueCtxSize)
	if b.perSeq < 2048 {
		b.log.Warn("per-sequence context budget is small; layout detection may be rejected",
			"per_seq_ctx", b.perSeq, "prompt_reserve", opts.PromptReserve,
			"hint", "increase model.ctx_size or lower model.n_batch_slots")
	}
	return b, nil
}

// Recognize 提交一次识别请求，由调度器分配序列并与其他请求合批解码。
func (b *yzmaBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (out string, err error) {
	defer func() {
		switch {
		case err == nil || errors.Is(err, ErrPartialOutput):
			b.failStreak.Store(0)
			b.lastOK.Store(time.Now().UnixNano())
			b.lastErr.Store("")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			// 客户端取消/页超时不是后端健康问题。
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

	// 像素转换在调用方 goroutine 里做，不占用调度循环（否则会阻塞其它序列解码）。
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
		// 调度器看到 ctx 取消后会回收该序列；resp 有缓冲，不会泄漏。
		return "", ctx.Err()
	case <-b.stop:
		return "", errBackendClosed
	}
}

func (b *yzmaBackend) Health() error {
	if b.model == 0 || b.mtmdCtx == 0 {
		return errors.New("infer/yzma: model not loaded")
	}
	// 连续失败且最近 5 分钟没有一次成功：视为推理后端已经卡死/OOM，
	// 让 /health 返回 503，交给部署层重启。偶发失败（最近还有成功）不触发。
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
		<-b.done // 等调度循环退出，之后才不会有人再碰 llama 句柄
		if b.rescueOn {
			<-b.rescueDone // 救援循环同样要先退出（它也可能在用 llama）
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
