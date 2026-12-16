# mineru-api — MinerU2.5 文档解析服务

基于 llama.cpp（经 [yzma](https://github.com/hybridgroup/yzma) Go FFI 绑定）运行
MinerU2.5-Pro-2604-1.2B GGUF 视觉语言模型，把 PDF/图片解析为 markdown 与结构化 JSON。
Go 单进程服务，支持 Nvidia GPU (CUDA)、Apple Silicon (Metal)、纯 CPU 三种运行方式。

```
client ─multipart→ mineru-api (Go 单进程, :8080)
  api → jobs(任务表/状态机/取消) → pipeline(逐页流水线)
      → pdf(macOS: CoreGraphics; 其他平台: go-pdfium WASM; 200 DPI, 长边 ≤3500)
      → imaging(1036×1036 布局图 / 区域裁剪+旋转+短边≥28+长宽比≤50)
      → infer(VLM) ─┬─ "Layout Detection:"   → mineru.ParseLayout
                    │       ↓ 裁剪
                    └─ "Text/Table/Formula/Image Analysis Recognition:"
      → mineru(OTSL→HTML、公式修复、equation_block 合并、merge_prev)
      → markdown 组装 + blocks JSON（真实归一化 bbox）
  运行时: purego dlopen libllama/libggml（CUDA/Metal/CPU 变体）
```

> **渲染器选择**：macOS 默认使用 CoreGraphics（通过 purego 调用，仍以
> `CGO_ENABLED=0` 构建）。PDFium 的 WASM 构建未实现 `fpdf_sysfontinfo`，
> 无法使用系统字体；当 PDF 的中文字体未嵌入（旧期刊常见的
> `/Type0 /Encoding /GBK-EUC-H` 且 FontDescriptor 无 `/FontFile`）时，
> 中文会被渲染成空白，VLM 只能输出标点噪声。CoreGraphics 使用系统字体回退，
> 能正确渲染这类 PDF。其他平台仍使用 PDFium；可用
> `MINERU_PDF_RENDERER=pdfium|coregraphics` 强制选择。

### 两阶段处理流程（对齐 MinerU / mineru-vl-utils）

1. **渲染**：PDF 按 `dpi/72` 缩放渲染，长边超过 `render_max_edge` 时改用
   `max_edge/长边`（默认 200 DPI、3500px）；图片输入直接使用原图。
2. **布局检测**：整页直接缩放到 1036×1036（忽略长宽比），发送
   `Layout Detection:`，解析
   `<|box_start|>x1 y1 x2 y2<|box_end|><|ref_start|>type<|ref_end|>`
   （0–1000 坐标 → 0–1）与 `<|rotate_*>|>` 旋转标记、`txt_contd_tgt`（merge_prev）。
   随后做两步清理：同类型同角度 IoU>0.9 去重；被 table 覆盖 ≥0.9 的
   text/equation/equation_block 剔除（表格内部文字交给表格识别）。
3. **区域识别**：按块从原图裁剪、按角度旋转（PIL 语义：正角逆时针）、
   长宽比 >50 时居中白边填充、短边 <28 时等比放大；再按类型选择提示词
   （table→`Table Recognition:`，equation→`Formula Recognition:`，
   image/chart→`Image Analysis:`（需开启），其余→`Text Recognition:`）。
   `image_caption` 被 image/chart/image_block 覆盖时丢弃；非独立图片块
   （image/chart 完全落在 image_block 内）跳过；过小的块
   （`(w>0.1 && h>0.1) || w*h>0.01` 不满足）跳过。
4. **确定性后处理**：OTSL→HTML、图像分析标签字段归类、list_item→text、
   `[Non-Text]` 占位清理、公式定界符/双下标/`eqqcolon`/`<`/花括号修复、
   equation_block 合并（多个 `\tag` 降级为括号编号）、公式加 `\[ … \]`。
5. **markdown 组装**：非空内容以空行连接，`merge_prev` 的 text 块并入上一段
   （CJK 边界不补空格）。

布局输出无法解析（模型未按记号流输出）时自动回退到单阶段整页
`Text Recognition:`，并在该页 `warnings` 中记录，任务仍可完成。

## 目录结构

```
server/
├── cmd/mineru-api/        # HTTP 服务
├── cmd/parse-cli/         # 单机 CLI（联调/基准）
├── internal/
│   ├── config/            # YAML + MU_* env 配置
│   ├── api/               # MinerU V1 REST 层（同步 file_parse + 异步 tasks/jobs）
│   ├── jobs/              # 内存任务表、状态机、取消传播
│   ├── pipeline/          # 渲染→两阶段版面处理→识别→后处理流水线
│   ├── pdf/               # macOS CoreGraphics（系统字体回退）+ go-pdfium WASM（其他平台）
│   ├── imaging/           # MinerU 图像预处理：布局缩放、裁剪旋转、短边/长宽比规整
│   ├── mineru/            # 布局解析、OTSL→HTML、公式/文本修复、markdown 组装
│   ├── infer/             # 推理后端抽象；mock 与 yzma（-tags llamacpp）
│   ├── prompt/            # MinerU 官方 prompt + Qwen2-VL chat 模板
│   ├── mdparse/           # 单阶段回退：markdown → 结构化 blocks（确定性解析）
│   ├── result/            # 结果 schema
│   └── adapters/          # 跨包接线胶水
├── deploy/docker/         # Dockerfile.cpu / Dockerfile.cuda / compose
├── scripts/               # build-mac.sh / build-linux-cpu.sh / smoke-test.sh
├── tools/gen-testdata/    # 生成 testdata/sample.{pdf,png}
└── testdata/
```

## 快速开始（开发机，mock 后端，无需模型/C++ 工具链）

要求 Go ≥ 1.26（go.mod 声明；GOTOOLCHAIN=auto 会自动下载）。

```bash
cd server
go test ./...                      # 全部单测（纯 Go）
make run                           # mock 后端启动 :8080
./scripts/smoke-test.sh            # 端到端冒烟（需 curl + python3）

# CLI 单文件解析
go run ./cmd/parse-cli -input testdata/sample.pdf -out /tmp/out
cat /tmp/out/full.md /tmp/out/result.json
```

## 真实模型运行（目标机）

### 1. 准备 llama.cpp 共享库（yzma 运行时 dlopen）

```bash
cd server
# 方式 A（推荐）：一条脚本 = 下载与 go.mod pin 版本一致的预编译共享库 + 构建二进制
./scripts/build-linux-cpu.sh                 # CPU；CUDA: PROCESSOR=cuda-12 ./scripts/build-linux-cpu.sh
./scripts/build-mac.sh                       # Mac mini（Metal）
# 等价手工命令（processor: cpu|cuda-12|cuda-13|metal|vulkan）：
go run github.com/hybridgroup/yzma@v1.30.0 install --lib ./lib --processor cpu --os linux

# 方式 B：从 yzma vendored llama.cpp 源码自编（需 cmake + C++ 编译器）
git clone https://github.com/hybridgroup/yzma && cd yzma && make setup   # 产物在 yzma/lib/
# CUDA 自编示例：cmake -B build -DBUILD_SHARED_LIBS=ON -DGGML_CUDA=ON && cmake --build build
```

### 2. 验证模型可加载（P1 go/no-go）

```bash
go run ./examples/vlm/ \
  -model  /models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \
  -mmproj /models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \
  -image  some-page.png
```

### 3. 构建并运行本服务

```bash
cd server
# Linux CPU / Mac：
./scripts/build-linux-cpu.sh        # 或 ./scripts/build-mac.sh（Metal）
# 需 CUDA 时以 -DGGML_CUDA=ON 编库后同样构建 Go 二进制（CGO_ENABLED=0）

MU_MODEL_BACKEND=yzma \
MU_MODEL_PATH=/models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \
MU_MODEL_MMPROJ=/models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \
MU_MODEL_NGL=99 \
MU_MODEL_LIB_DIR=/path/to/yzma/lib \
  ./bin/mineru-api                  # yzma 后端需 -tags llamacpp 构建，见 Makefile
```

### Docker

```bash
# CPU
docker compose -f deploy/docker/docker-compose.yml --profile cpu up
# CUDA
docker compose -f deploy/docker/docker-compose.yml --profile cuda up
# 模型以只读卷挂载：-v $PWD/model:/models:ro（不打进镜像）
```

## API（兼容 MinerU V1 / 3.x）

接口路径默认不携带版本前缀（如 `/health`、`/tasks`）；`/v1/...` 作为别名保留，
供旧客户端使用。响应中的 `status_url`、`result_url`、`links` 一律输出不带
`/v1` 的路径。同步与异步共用同一任务存储：`task_id` 即 `job_id`。
本服务 `tier` 只有 `standard`（默认）；`output_formats` 支持
`markdown`、`middle_json`、`structured_content`、`zip`，`html`/`latex`/`docx`
返回 403 `feature_requires_api_key`。

### 提交方式（同步/异步一致）

| Content-Type | 说明 |
|---|---|
| `application/json` | 选项只能放在 body；带任何 query 参数 → 400 |
| `multipart/form-data` | 文件字段名必须为 `files`（可重复）；选项放 query |
| `application/octet-stream` | 必须带 query `filename`；`sha256sum` 可选；必须带 `Content-Length` |

query 选项：`tier=flash|basic|standard|advanced`、`ocr_mode=auto|txt|ocr`、
`page_range=1-3,5`、`output_formats`（可重复，默认 `markdown`）。
单文件 ≤ 200 MiB，单任务 ≤ 100 个文件，inline 源解码后 ≤ 1 MiB。

JSON body：

```jsonc
{
  "files": [{
    "source": {"type": "file_id", "file_id": "file_..."},
    "page_range": "1-10"                       // 可选
  }],
  "tier": "standard",                          // 可选
  "ocr_mode": "auto",                          // 可选
  "output_formats": ["markdown", "middle_json"] // 可选
}
```

`source` 判别联合：

| type | 字段 | 说明 |
|---|---|---|
| `file_id` | `file_id` | 复用已上传/已提交的文件 |
| `inline` | `name`, `data`(base64) | 小文件直接内联 |
| `url` | `url` | 任务执行时下载；仅 https（http 需服务端允许） |
| `local` | `path` | 默认关闭，需 `allow_local_source` |

### POST /v1/file_parse（同步，V1 信封）

> 注意：不带 `/v1` 的 `POST /file_parse` 是 MinerU 3.x 兼容接口，参数与响应
> 均不同，见下一节。

提交并等待完成。query：`response_format=json|zip`（默认 `json`）、
`wait_timeout` 1–3600 秒（默认 300）。等待超时返回 `202` + 任务状态体，
任务继续在后台运行。

- `200` + JSON：`files[].content` 内联
  `markdown` / `middle_json` / `structured_content`。
- `200` + ZIP：需请求 `output_formats=zip`（`response_format=zip` 时自动追加）。
  单文件直接返回该文件 zip（`full.md` + `middle.json` + `structured.json` +
  `images/`）；多文件为 `manifest.json` + `0001/`、`0002/`…
- `409`：任务 `failed` / `canceled`。
- ZIP 响应头：`X-MinerU-Task-Id`、`X-MinerU-Task-Status`、
  `Content-Disposition`。

### POST /file_parse（MinerU 3.x 同步兼容）

参数与响应信封与 MinerU 3.x 保持一致，便于直接替换官方服务：

```bash
curl -X POST http://localhost:8080/file_parse \
  -F "return_md=true" -F "files=@a.pdf" -v --max-time 30
```

请求为 `multipart/form-data`（不支持 query 参数）：

| 字段 | 默认 | 说明 |
|---|---|---|
| `files` | 必填 | 文件字段，可重复；缺失/空文件 → 400 |
| `return_md` | `true` | 返回 `results.<stem>.md_content` |
| `return_middle_json` | `false` | 返回 `results.<stem>.middle_json` |
| `response_format_zip` | `false` | 返回 zip（`full.md` + `middle_json.json` + `images/`） |
| `start_page_id` / `end_page_id` | 0 / 99999 | 0 起、双闭；`end_page_id=99999` 表示到最后一页 |
| `return_images` | `false` | 返回 `results.<stem>.images`（文件名 → base64，与 markdown 中 `images/<name>` 对应） |
| `return_content_list` / `return_model_output` | `false` | 接受但不生成（响应中不含对应键，仅记 warn 日志） |

其余 3.x 字段（`lang_list`、`backend`、`parse_method`、`formula_enable`、
`table_enable`、`server_url` 等）接受并忽略；未知字段同样忽略。所有文件共用
同一页范围，以去扩展名的文件名作为 `results` 键（重名后者覆盖前者）。

响应：

```jsonc
{
  "task_id": "job_...",
  "status": "completed",           // completed|partial|failed|canceled
  "backend": "vlm-llama-cpp",      // api.legacy_backend
  "file_names": ["a"],
  "created_at": "2026-01-01T00:00:00.000000+00:00",
  "started_at": "2026-01-01T00:00:00.000000+00:00",
  "completed_at": "2026-01-01T00:00:05.000000+00:00",
  "error": null,                   // 失败/部分失败时为 {"type","code","message","param"}
  "status_url": "/tasks/job_...",
  "result_url": "/tasks/job_.../result",
  "version": "4.0.0",
  "results": {"a": {"md_content": "# …"}}
}
```

- 全部成功 → `200`；`partial` → `200` 且 `error` 给出首个失败原因；
  `failed` → `500`；任务被取消 → `409`。
- `return_images=true` 时额外输出 `results.<stem>.images`：
  `{ "<文件名>": "<base64>" }`，文件名与 markdown 中 `![](images/<文件名>)` 一致。
- 请求本身非法（缺文件、非法字段、文件超限等）→ `400`/`413` +
  V1 错误信封（`{"error":{...,"code":...}}`）。
- 模型/解析异常、单页超时等写入文件级 `error`，并汇总到顶层 `error`，
  不会被静默吞掉。
- 等待上限由 `api.legacy_wait_timeout` 控制；`0` 表示一直等到任务结束
  （客户端断开不会中断后台任务）。

### POST /tasks（异步；`/v1/tasks` 为别名）

`202`：

```jsonc
{
  "task_id": "job_...",
  "status_url": "/tasks/job_...",
  "result_url": "/tasks/job_.../result",
  "status": "queued",
  "created_at": "2026-01-01T00:00:00Z",
  "started_at": null,
  "finished_at": null,
  "tier": "standard",
  "output_formats": ["markdown"],
  "access_level": "anonymous",
  "progress": {"completed": 0, "failed": 0, "total": 1},
  "files": [{
    "file_id": "file_...", "name": "a.pdf", "page_range": "1-3",
    "status": "queued", "parse": null, "output_files": null, "error": null
  }],
  "links": {"self": "/tasks/job_...", "cancel": "/tasks/job_..."}
}
```

- `GET /tasks/{task_id}` → `200` 任务状态；`page_range` 在完成后替换为
  实际解析范围，`output_files` 给出各产物 `file_id`。
- `DELETE /tasks/{task_id}` → 取消：`200` 返回 canceled；
  已终态 → `409 job_already_terminal`。
- `GET /tasks/{task_id}/result?response_format=json|zip`：
  `200` 结果（`files[].content` 内联 markdown/JSON）；未结束 → `202` + 状态体；
  `failed`/`canceled` → `409`。

`/parse/jobs` 提供同一套能力（响应使用 `job_id`，链接指向
`/parse/jobs/{job_id}`）：`POST` 创建、`GET` 列表、`GET` 单个、`DELETE` 取消。

### 上传与文件

大文件可先走上传：

1. `POST /uploads`
   `{"filename":"a.pdf","bytes":123,"mime_type":"application/pdf"}`
   （可选 `purpose=parse|input_image`、`expires_after={anchor,seconds}`，
   TTL 3600–2592000 秒）→ `status=pending` + `upload_url`。
2. `PUT /uploads/{id}/content`，`Content-Type` 按响应中的 `upload_headers`。
3. `POST /uploads/{id}/complete` → `status=completed` + `file` 对象。
4. 提交任务时用 `{"type":"file_id","file_id":"file_..."}`。

`GET /uploads/{id}` 查询；`POST /uploads/{id}/cancel` 取消。
`GET /files`、`GET /files/{id}`、`DELETE /files/{id}`；
`GET /files/{id}/content` 仅允许下载解析产物（源文件 → 403）。

### 状态与错误

- 任务：`queued|running|completed|partial|failed|canceled`
- 文件：`queued|running|completed|failed`
- 上传：`pending|completed|cancelled|expired`

错误信封：

```json
{"error":{"type":"invalid_request_error","code":"invalid_page_range","message":"…","param":"files.0.page_range"}}
```

常用 code：`invalid_request`、`invalid_page_range`、`unsupported_output_format`、
`unsupported_source`、`file_hash_mismatch`、`upload_size_mismatch`、
`feature_requires_api_key`(403)、`job_not_found|file_not_found|upload_not_found`(404)、
`job_already_terminal`(409)、`file_too_large`(413)、`engine_dead`/`server_shutting_down`(503)。

任务级异常始终可见：

- 每个文件失败时 `files[].error` 给出 `{type, code, message}`；
- 任务状态体顶层的 `error` 汇总首个失败文件（消息带文件名前缀），
  `partial`/`failed` 都会输出，不会静默吞掉；
- 源不可读（file_id 不存在、URL 下载失败、local 路径不存在）、
  格式不支持、超时（`parse_timeout`）、模型/渲染异常（`engine_error`）
  均映射为上述信封；同步 `/v1/file_parse` 请求超时返回 `202` + 当前状态
  （含已完成文件的错误），后台任务继续运行。

### 其它接口

- `GET /health`：`200 {"status":"ok","version":"4.0.0","features":{…}}`；
  引擎不可用 → `503`。
- `GET /models`、`GET /models/{model}`：虚拟模型 `mineru-4.0.0`。
- `GET /tiers`：`standard`。
- `GET /usage`：本进程累计文件/页数与限额。

## 配置

`config.example.yaml` 有全部键的注释样例。优先级：默认值 < YAML（`-config` 或 `MU_CONFIG`）< `MU_*` 环境变量。

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `MU_SERVER_PORT` | 8080 | 监听端口 |
| `MU_SERVER_READ_TIMEOUT` | 10m | 请求体读取超时（支持 200MiB 上传） |
| `MU_SERVER_READ_HEADER_TIMEOUT` | 10s | 请求头读取超时 |
| `MU_SERVER_IDLE_TIMEOUT` | 120s | keep-alive 空闲超时 |
| `MU_SERVER_SHUTDOWN_TIMEOUT` | 60s | 优雅停机等待任务退出的上限 |
| `MU_SERVER_JANITOR_INTERVAL` | 10m | 过期文件/任务清理周期 |
| `MU_SERVER_MAX_UPLOAD_MB` | 200 | 单文件上限（V1 默认 200 MiB） |
| `MU_SERVER_WAIT_MAX_PAGES` | 3 | 兼容保留（V1 同步等待由 `wait_timeout` 控制） |
| `MU_SERVER_MAX_FILES_PER_JOB` | 100 | 单任务文件数上限 |
| `MU_SERVER_MAX_CONCURRENT_JOBS` | 1 | 同时运行的解析任务数（其余排队） |
| `MU_SERVER_MAX_QUEUED_JOBS` | 100 | 排队+运行任务上限；满时返回 429 |
| `MU_SERVER_JOB_TIMEOUT` | 60m | 单任务总超时（超时状态 `job_timeout`） |
| `MU_SERVER_FILE_RETENTION_HOURS` | 24 | 文件/任务保留时长 |
| `MU_SERVER_ALLOW_HTTP_SOURCE` | false | 允许 `url` 源使用 http:// |
| `MU_SERVER_ALLOW_LOCAL_SOURCE` | false | 允许 `local` 源（容器内慎用） |
| `MU_API_MAX_JSON_BODY_MB` | 256 | JSON 请求体上限 |
| `MU_API_MAX_INLINE_MB` | 1 | `inline` 源解码后上限 |
| `MU_API_MAX_PAGES_PER_FILE` | 1000 | 单次解析选中页数上限（解析前强制；page_range 子集也受限） |
| `MU_API_DEFAULT_WAIT_TIMEOUT` | 300s | `/v1/file_parse` 默认等待时长 |
| `MU_API_MAX_WAIT_TIMEOUT` | 3600s | `wait_timeout` 允许的最大值 |
| `MU_API_LEGACY_WAIT_TIMEOUT` | 0 | 3.x `/file_parse` 等待上限；0=一直等待 |
| `MU_API_LEGACY_MAX_PAGE_ID` | 99999 | 3.x `end_page_id` 上限（0 起，兼作“到末尾”哨兵） |
| `MU_API_LEGACY_BACKEND` | vlm-llama-cpp | 3.x 响应 `backend` 字段 |
| `MU_API_MAX_FORM_FIELD_BYTES` | 65536 | 3.x multipart 单个标量字段上限 |
| `MU_API_UPLOAD_TTL` / `MU_API_MAX_UPLOAD_TTL` | 1h / 720h | 上传会话默认/最大有效期 |
| `MU_API_URL_FETCH_TIMEOUT` | 60s | `url` 源下载超时 |
| `MU_API_FILE_LIST_DEFAULT_LIMIT` / `MU_API_FILE_LIST_MAX_LIMIT` | 100 / 1000 | `GET /files` 分页 |
| `MU_API_JOB_LIST_DEFAULT_LIMIT` / `MU_API_JOB_LIST_MAX_LIMIT` | 20 / 100 | 任务列表分页 |
| `MU_MODEL_BACKEND` | mock | `mock`\|`yzma` |
| `MU_MODEL_PATH` / `MU_MODEL_MMPROJ` | — | 主模型 / mmproj GGUF 路径 |
| `MU_MODEL_LIB_DIR` | 空 | llama.cpp 共享库目录 |
| `MU_MODEL_NGL` | 0 | GPU offload 层数（CUDA/Metal 设 99） |
| `MU_MODEL_THREADS` | 4 | CPU 线程 |
| `MU_MODEL_CTX_SIZE` / `MU_MODEL_MAX_TOKENS` | 16384 / 8192 | 上下文 / 生成上限；`ctx_size` 均分给 `n_batch_slots` 条序列 |
| `MU_MODEL_TEMP` | 0.0 | 采样温度 |
| `MU_MODEL_N_UBATCH` | 2048 | llama.cpp 物理批大小（vision token 一次前填上限；0=库默认 512） |
| `MU_MODEL_FLASH_ATTN` | auto | flash attention：`auto`\|`on`\|`off` |
| `MU_MODEL_N_BATCH_SLOTS` | 4 | 多序列合批槽位（llama `n_seq_max`）：多个块/页的 token 合进一次 `llama_decode`；1=关闭合批 |
| `MU_MODEL_KV_UNIFIED` | false | 所有序列共用一块 KV；合批预算按"每序列独占"计算，保持 false |
| `MU_MODEL_RESCUE` | true | 救援上下文：主上下文放不下的请求（超过 `ctx_size/n_batch_slots`）独占重跑一次，保住内容；内存紧张可关 |
| `MU_MODEL_RESCUE_CTX` | 0 | 救援上下文 `n_ctx`；0 = 与 `ctx_size` 相同 |
| `MU_MODEL_LLAMA_LOG` | false | 打开 llama.cpp 自身日志（排查 KV 分配失败时临时开启） |
| `MU_INFERENCE_CONCURRENCY` | 4 | 在途识别数；yzma 后端自动收敛到 `n_batch_slots` |
| `MU_INFERENCE_PER_PAGE_TIMEOUT` | 300s | 单页超时 |
| `MU_INFERENCE_MAX_PIXELS` | 1073296 | 1036×1036 像素预算 |
| `MU_INFERENCE_PROMPT_RESERVE` | 2048 | `ctx_size` 中预留给 prompt/vision token 的余量 |
| `MU_INFERENCE_MAX_INPUT_PIXELS` / `MU_INFERENCE_MAX_IMAGE_DIMENSION` | 50,000,000 / 30,000 | 输入图像解码上限（防解压炸弹） |
| `MU_INFERENCE_PDF_INSTANCE_TIMEOUT` | 30s | 获取 pdfium WASM 实例的超时（仅 PDFium 渲染器） |
| `MU_INFERENCE_PDF_POOL_MIN_IDLE` / `_MAX_IDLE` / `_MAX_TOTAL` | 1 / 2 / 2 | pdfium 实例池大小（仅 PDFium 渲染器） |
| `MINERU_PDF_RENDERER` | auto | 渲染器覆盖：`pdfium` / `coregraphics`；默认 macOS 用 CoreGraphics，其他平台用 PDFium |
| `MU_PIPELINE_RENDER_PREFETCH` | 2 | 渲染 prefetch 页数 |
| `MU_PIPELINE_RUN_CONCURRENCY` | 2 | 同时在跑的任务数上限（排队而非并发挤爆渲染池） |
| `MU_PIPELINE_PAGE_CONCURRENCY` | 2 | 同一任务内并发处理的页数：下一页布局检测与当前页识别重叠，合批解码才有活干 |
| `MU_PIPELINE_TWO_STAGE` | true | MinerU 两阶段流程（布局检测→区域识别）；false=整页单阶段 |
| `MU_PIPELINE_RENDER_DPI` | 200 | PDF 渲染 DPI（MinerU 默认 200） |
| `MU_PIPELINE_RENDER_MAX_EDGE` | 3500 | 渲染图像长边上限 px |
| `MU_PIPELINE_LAYOUT_IMAGE_SIZE` | 1036 | 布局检测输入边长（直接缩放，忽略长宽比） |
| `MU_PIPELINE_MIN_IMAGE_EDGE` | 28 | 区域裁剪图短边下限（不足则等比放大） |
| `MU_PIPELINE_MAX_IMAGE_EDGE_RATIO` | 50 | 区域裁剪图最大长宽比（超过则居中白边填充） |
| `MU_PIPELINE_IMAGE_ANALYSIS` | true | 开启 image/chart 的 `Image Analysis:`：图表输出 `<details>` 数据表，图片块输出 `![](images/<sha256>.jpg)` |
| `MU_PIPELINE_IMAGE_ANALYSIS_IMAGES` | false | 普通 `image` 块是否也做图像分析；默认只分析 `chart`，避免装饰性照片被小模型幻觉成文本 |
| `MU_PIPELINE_INCLUDE_CHART_DETAILS` | false | 图表 `<details>` 数据是否进入 markdown；false 时仍保留在 structured_content/middle_json |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_EDGE` | 0 | 图表裁剪短边下限（0=沿用 `min_image_edge`）；放大可改善小图表刻度识别，代价是更慢 |
| `MU_PIPELINE_IMAGE_ANALYSIS_MARGIN` | 0 | 图表裁剪外扩比例（如 0.02=四周各扩 2%），兜住被版面框裁掉的坐标轴/图例 |
| `MU_PIPELINE_LAYOUT_DEDUP_IOU` | 0.9 | 布局块同类型去重 IoU 阈值 |
| `MU_PIPELINE_INTERNAL_BLOCK_RATIO` | 0.9 | 被表格覆盖比例的剔除阈值（text/equation） |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_SIZE` | 0.1 | 图像分析最小块短边（归一化） |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_AREA` | 0.01 | 图像分析最小块面积（归一化） |
| `MU_LOG_LEVEL` / `MU_LOG_FORMAT` | info / text | 日志 |

## 平台矩阵

| 平台 | llama.cpp 库 | 构建 | 备注 |
|---|---|---|---|
| Linux CPU | `yzma install` CPU 版或 cmake 自编 | `CGO_ENABLED=0 go build` | Docker: Dockerfile.cpu |
| Linux CUDA | `-DGGML_CUDA=ON` 或预编译 CUDA 版 | 同上 | Docker: Dockerfile.cuda, `--gpus all` |
| macOS Metal | `make setup`（自动 Metal）或预编译 | 同上 | scripts/build-mac.sh；勿用 Docker（容器无 Metal） |
| Windows | — | 仅开发/测试（mock） | 无 C++ 工具链时 yzma 后端不可运行 |

资源预估：权重 0.4GB + mmproj 0.7GB + 激活；GPU ~2–3GB VRAM（ngl=99），CPU ~2GB RAM。

## 吞吐调优（多序列合批）

1.2B 模型逐 token 解码时几乎全在等权重/显存带宽，算力空闲。后端把「多个在途请求」
分配到不同序列（llama `n_seq_max`），每步把所有活跃序列的下一个 token 打进**一次**
`llama_decode`，权重读取被摊薄。相关参数：

| 参数 | 默认 | 作用 |
|---|---|---|
| `model.n_batch_slots` | 4 | 合批槽位数 = 同时在解的请求数；`1` 关闭合批 |
| `model.ctx_size` | 16384 | 均分为槽位预算（16384/4=4096 prompt+生成） |
| `inference.concurrency` | 4 | 在途识别数；yzma 后端自动收敛到 `n_batch_slots` |
| `pipeline.page_concurrency` | 2 | 同任务内并行页数：下一页布局检测与当前页识别重叠 |
| `model.n_ubatch` | 2048 | 前填物理批大小（整张 1036² 版面图一次前填） |

- 合批只有在**多请求同时在途**时才有效：`concurrency` 与 `n_batch_slots` 要同向调，
  否则信号量会把请求串起来。
- 观察：`MU_LOG_LEVEL=debug` 后每次识别输出一行 `yzma recognize`（`prompt_tokens`/
  `gen_tokens`/`prefill_ms`/`total_ms`），页级 `page processed` 给出 `layout_ms`/
  `recognize_ms`。
- 生成顶到每序列预算会打 `yzma output truncated at per-sequence budget`（输出按预算截断，
  该页记一条 `output truncated (backend resource limit)` 告警，不是静默丢内容）；
  此时调大 `ctx_size` 或调小 `n_batch_slots`。这种情况**不转**救援：
  需要这么长输出的请求在整段上下文里重跑更慢，很可能把页拖过 `per_page_timeout`
  ——而页超时会让整份文档失败，保留半截比整单作废好。`rc=1` 失败才会转救援。
- 回滚到逐个请求解码：`MU_MODEL_N_BATCH_SLOTS=1`（配合 `MU_INFERENCE_CONCURRENCY=1`）；
  怀疑 flash-attn 影响质量或速度时 `MU_MODEL_FLASH_ATTN=off`；显存吃紧
  `MU_MODEL_N_UBATCH=512`。
- 合批会改变 GEMM/batch 形状，极端情况下 greedy 采样可能与逐请求解码有**个别 token
  差异**。对质量敏感时用 `parse-cli` 与逐请求解码的结果对照一次。

### 稳定性：失败不再向上传导

原则是**失败不外溢**：一次解码撑不住，不该让块失败；一个块失败，不该让整页失败；
一页失败，不该让已经算完的几十页作废。按层看：

| 层 | 触发条件 | 行为 | 日志 |
|---|---|---|---|
| 后端自愈 | 前填/解码 rc=1 | 先做故障隔离（见下）；隔离给不出结论才清空整个 KV，把在途请求重新排队前填（每请求最多 2 次） | `kv exhausted for a single sequence; isolating it` / `kv cache exhausted; cleared cache and re-queued request` |
| 救援上下文 | 重启后仍在同一位置 rc=1（或 KV 清空失败、或隔离判定这条自己放不下） | 交给 `n_seq_max=1` 的第二个上下文独占重跑（整段 `ctx_size` 都是它的预算），内容保完整 | `request queued for rescue context` / `request rescued in dedicated context` |
| 后端降级 | 救援不可用（未开启 / 创建失败 / 也放不下） | 交回**已经生成的那部分文本** + `infer.ErrPartialOutput`，不再报错 | `rescue failed; returning partial output` / `kv cache unrecoverable; returning partial output` |
| 块 | 单个区域识别报错 | 该块内容留空、其余块照常产出 | `block recognition failed` |
| 块 | 后端只交回半截 | 保留半截内容 + 页告警 `... output truncated (backend resource limit)` | — |
| 页 | 整页所有区域都失败 | 该页留空 + 告警 `page failed: ...`，继续处理其它页 | `page failed; leaving it empty and continuing` |
| 页 | 页超时 / 渲染失败 | 整份文档终止（渲染池或后端已经不可用，继续跑只会产出更多坏页） | `page N exceeded per_page_timeout` |
| 任务 | 失败页数 > `max(2, 页数的 10%)` 或全部页失败 | 判 `failed`，错误信息给出首个失败页与原因 | `task failed` |

坏页被容忍时任务仍是 `succeeded`：坏页会在 `result.pages[]` 里占位（`markdown` 为空，
`warnings` 有说明），`meta.warnings` 第一条是汇总（`N of M pages failed and were left empty
(first: page X: ...)`）。**客户端要读 warnings**，否则会以为解析完整；3.x 兼容接口
（`/file_parse`）不返回 warnings，只能从服务端日志的
`page failed; leaving it empty and continuing` / `parse finished with failed pages` 看到。

单次识别失败仍会重试一次（`vlm recognize failed; retrying once`）；有损输出不重试 ——
重试救不回被截断的尾部，只会再花一次前填。任务表 `failed` 是终态，重提要从第 1 页重来，
所以上表优先选择"少一点内容"而不是"整份失败"。

#### KV 耗尽（`decode failed rc=1`）的定位

`rc=1` 是 llama.cpp 的 **NoKvSlot**：`llama_decode` 在 prepare 阶段给这批 token
找不到 KV cell。要点：**它是整批失败**（`llama-context.cpp` 在 `FAILED_PREPARE` 时
直接返回，整批 token 一个都没解码），所以一次失败会同时打十几行 `yzma decode failed`，
里面只有**一条**是真凶 —— 日志里 `pos` 最大的那条，其余只是被连累的。

排查经验（实测）：失败时把各序列的 `pos` 加起来往往只占 ctx 的 20%–25%
（如 `pos=70/169/227/3185`，合计 ~3.7k / 16384），**不是容量占满，而是分配失败**；
同一请求会在同一位置稳定复现。`yzma decode failed` 会带上每条序列的
`prompt_tokens`/`gen_tokens`/`budget`/`kv_pos_max` 和 `kv_unified`/`kv_can_shift`，
据此先判断方向：`kv_pos_max` 远小于 `budget` 却 rc=1，问题不在这一条自己。

##### 位置数 ≠ KV cell 数：图像请求曾经把预算算超（已修）

MinerU2.5 是 Qwen2.5-VL 架构，用 M-RoPE：`mtmd_image_tokens_get_n_pos()`
（`mtmd.cpp`）对 `MTMD_POS_TYPE_MROPE` 返回 `max(nx, ny)`，而图像占用的 KV cell
是 `n_tokens()` = `nx*ny`。`mtmd-helper` 把这个"位置数"加进 `n_past`，所以一条
带图的请求**前填后看不到真实的 cell 占用**。

按本项目的预处理尺寸算（每 28 px 一个视觉 token）：布局检测输入 1036×1036 →
37×37 = **1369 个 cell，位置只有 37**；裁一块 728×1036 的整页 → 26×37 = 962 个
cell，位置仍是 37。旧代码把 `nPast`（位置数）当成 cell 占用去算生成预算，每条图像
请求因此少算 900–1300 个 cell —— 远超 `kvReserve`（512），于是**输出超过
`4096 - 图像cell`（约 2700–3200 token）的请求必然 rc=1**：日志里长块在
`gen=3209` / `3247` / `3627` 处被撞掉，正对应不同图像占掉的那几百到一千多个
cell；而 `budget` 还是 `52 + 8192` 这类虚高的数，判 stuck / 重启 / 救援因此
全被触发，页耗时飙到 90s+。

现在前填后用 `chunksCells()`（累加每个 chunk 的 `InputChunkGetNTokens`，即真实
cell 数）算预算，`prompt_cells` 会随日志输出。这是**我们自己的记账错误**，不是
llama.cpp 的容量问题：修好之后同一请求只在真正超出预算时才截断，不再制造
rc=1/重启/救援风暴。生成位仍从 `n_past`（位置数）接着排 —— 位置和 cell 是两套
计数，不能混。

已做的加固：

1. **预留余量**：每序列预算 = `(llama.NCtx - 512) / n_batch_slots`，各序列合计不超过
   `ctx_size - 512`（此前按 `ctx_size / slots` 满打满算，零余量）。
2. **按序列独占 KV**：`kv_unified=false`（默认）。合批预算的模型是"每条序列独占
   `ctx_size/slots`"，共用一块 KV 时多条序列争抢同一段 cell，分配从环形 head 推进，
   一条长序列的 cell 会把 head 前方的空间切碎 —— 这会表现为"缓存只用了一小半
   却报 NoKvSlot"。启动日志会打印实际生效的 `n_seq_max` / `n_ctx_seq`（都是
   `llama_n_seq_max` / `llama_n_ctx_seq` 查回来的真值，不是请求值）/ `kv_unified` /
   `kv_can_shift` / `defrag_thold`。
3. **回收校验**：`llama_memory_seq_rm` 之后用 `llama_memory_seq_pos_max` 复核序列真的
   空了；有残留会打 `kv cells survived seq_rm ... need_clear=true` 并在空闲时整块清一次
   （只允许前 2 次，避免检测口径不符时每个请求都触发清空）。
4. **故障隔离（不连累同批）**：rc=1 后先判断能不能确定"就是某一条自己放不下"——
   它的 `pos` 接近每序列预算，或明显是最大的那条（≥ 次大的两倍）。能确定就把**只有
   它**交给救援/降级、释放它的槽位，然后**原样重试这一批 decode**：其它序列保留已经
   生成的 token 与 KV，不必清空缓存、不必重做视觉编码、也不必把同一段生成重跑一遍
   （实测一次 3000 token 的长块，旧逻辑要先白跑两轮 ≈ 20s 才轮到救援）。判断不出来
   才走"清空 + 全部重排"，每次失败最多隔离 2 条，避免把整块缓存的问题误判成一串长块。
   隔离依赖"位置只在 decode 成功后推进"（`decodeStep` 的 `batchPos`）：失败时
   `sl.pos` 不动，重试把同一个 token 放回同一个位置，KV 里不会留空洞。
5. **自愈 + 降级**：见上表前五行。
6. **按 KV cell 记账**：生成预算 = 每序列预算 − 前填实际占用的 **cell** 数
   （`chunksCells()`），不是 − `n_past` 位置数；图像在 M-RoPE 下两者相差
   `nx*ny - max(nx,ny)`，见上一节。日志同时给出 `prompt_tokens` 与 `prompt_cells`。
   预算用尽时按 `infer.ErrPartialOutput` 交回半截，pipeline 会为该页记一条
   `output truncated (backend resource limit)` 告警 —— 内容不完整这件事不再静默。
   prompt 本身就超出每序列预算的请求不会报错，而是直接交给救援上下文（它整段
   `ctx_size` 都可用）；救援不可用时按有损成功交回。

#### 每序列预算的物理上限与救援上下文

`kv_unified=false` 时 llama.cpp 会把 `n_ctx` **按序列切开**：
`n_ctx_seq = n_ctx / n_seq_max`（`llama-context.cpp`），每段 `kv_size = n_ctx_seq`。
所以 `ctx_size=16384, n_batch_slots=4` 时单条请求的物理上限就是 4096（我们的预算
3968）—— 超过它的请求在主上下文里重启多少次都会在同一个位置 `rc=1`，重试本身
不可能成功。另一类 rc=1（碎片/回收问题）也可能让请求稳定卡在小得多的位置。

两种情况下正确的出路都是「换一块更大的、干净的 KV」：`model.rescue`
（默认开）会在第一次需要时**懒创建**第二个上下文（同一份模型权重、`n_seq_max=1`、
`n_ctx_seq` = 整段 `ctx_size`），让这类请求独占重跑：

- **触发**：重启次数用尽或判为 stuck（同一位置稳定 rc=1），KV 整块清空失败，或
  故障隔离判定"这条自己放不下"（`pos` 接近每序列预算 / 明显最长的那个）——后者不再
  浪费两轮重启，直接送救援。另外，**prompt 本身**（大图在 M-RoPE 下占 `nx*ny`
  个 cell）超出每序列预算时也直接送救援，而不是让这个块变成空内容。
- **触发条件之外不动**：生成顶到每序列预算（`output truncated at per-sequence budget`）
  不转救援 —— 这类请求要的输出本来就极长，重跑更久，很可能拖过页级超时（页超时会让
  整份文档失败）；半截内容 + 告警是更好的结果。
- **代价**：额外约 0.5 GB KV（16k 上下文）+ 与主路径共享的算力；只在真的需要时分配，
  内存紧张可 `MU_MODEL_RESCUE=false`（退回有损成功）或 `MU_MODEL_RESCUE_CTX=8192`。
- **节流**：请求 ctx 的剩余时间不足 `15s` 时不启动救援；救援进行中剩余时间不足 `2s`
  时主动收尾成交回半截。两者都是为了不把页拖过 `per_page_timeout`。
- **不阻塞主路径**：救援在独立 goroutine + 独立上下文里跑，主调度器照常合批（算力
  是共享的，救援期间主路径的解码速度会慢一些）；两者共用 mtmd 视觉编码器，这部分
  用互斥锁串行（抢占只发生在罕见的前填窗口）。
- **兜底**：救援创建失败（多半是内存不够）只记一次日志，此后直接降级；救援失败时
  交回主路径/救援中内容更长的那一份 + `ErrPartialOutput`，绝不会比不救援更差。
- 救援请求的 `max_tokens` 不受每序列预算限制（仍受 `model.max_tokens` 约束）。

仍复现时按这个顺序排查/规避：

| 动作 | 判断 |
|---|---|
| 看有没有 `kv exhausted for a single sequence; isolating it` | 说明失败被定位到某一条长输出上，其余请求没被连累（不再整批重跑） |
| 看有没有 `request rescued in dedicated context` | 有 → 内容已保住，只是慢一点；频繁出现说明 `ctx_size/n_batch_slots` 配小了 |
| `MU_MODEL_LLAMA_LOG=true` 跑一页 | 抓 llama.cpp 原始 `n_ctx_seq` / `kv_size` / `failed to find a slot` 行 |
| `MU_MODEL_LLAMA_LOG=true LLAMA_KV_CACHE_DEBUG=1` | `find_slot` 每次打印每段 KV 的 `used/head/size`（`stream[3], used=4096, head=..., size=4096`）—— 直接看出是哪一段满了、`size` 是不是预期的 `n_ctx_seq` |
| `MU_MODEL_N_BATCH_SLOTS=1` | 只剩单序列仍复现 → 与多序列无关，是单序列 KV 回收问题 |
| `MU_MODEL_CTX_SIZE=24576` | 抬高每序列预算（每序列 6016），救援也更少触发 |
| `MU_MODEL_N_BATCH_SLOTS=3` | 每序列 5290，牺牲一点合批规模换余量 |
| 某条 `"\nImage Analysis:"` 总是跑满生成预算（`gen_tokens` 3k–8k、`chars` 2 万+） | 可能是真的超长表格（`<details>` 数据表），也可能是贪心解码在重复（上游有"重复行/mermaid 重复"检测，本实现未移植）。先看 debug 日志里 `yzma recognize` 的 `chars`：明显在复读就是后者，可 `MU_MODEL_CTX_SIZE=24576`（每序列 6016）给足预算，或关掉 `MU_PIPELINE_IMAGE_ANALYSIS` |

## 测试与验证

```bash
go test ./...                 # 纯 Go 全量单测（mock/WASM 均可本机跑）
./scripts/smoke-test.sh       # 对运行中服务的端到端冒烟
go test -tags llamacpp ./...  # 含 yzma 后端的编译检查（需共享库才能运行）
```

- `parse-cli -backend yzma` 用于目标机首验与质量对照（对照官方 mineru vlm-http-client）。
- 真实模型质量/性能基准（每页延迟、RAM/VRAM）在 P1 阶段回填本 README。

## 已知边界

- 与 MinerU 上游的差异（不影响主流程）：
  - 表格区域识别前不做表格像素掩码（上游 `mask_table_contents` 会把表格
    内部文字涂白，依赖 PIL 级联操作，本实现未移植）。
  - 公式深度启发式（`equation_big`、`equation_left_right` 的嵌套比例判断）
    与图像分析的重复性检测（mermaid/表格重复行）未移植，仅保留语法修复。
  - 本服务只承载 VLM 路径（等价 OCR 模式）；页眉/页脚/页码等在后处理阶段
    （`AbandonParatext`）统一隐藏，不再走 txt 模式的 `not_extract_list` 分支。
- 布局检测输出无法解析时回退整页 `Text Recognition:`，此时 blocks 的 `bbox`
  为 null（由 markdown 解析得到），并在该页 `warnings` 中注明。
- `image`/`chart` 块的输出与 MinerU renderer DEFAULT 模式对齐：先写图片引用
  `![](images/<sha256>.jpg)`，图表识别结果再包一层
  `<details><summary>line</summary>…</details>`。图片素材随 ZIP 产物写入
  `images/` 目录（批量任务为 `0001/images/…`），`parse-cli -out` 也会落盘。
  关闭 `MU_PIPELINE_IMAGE_ANALYSIS` 后不再调用图像分析模型，但图片引用仍会输出。
- Markdown 渲染对齐上游：`doc_title`/`title`/`paragraph_title` 输出为
  `# 标题`，页眉/页脚/页码/侧栏/脚注等辅助块默认隐藏
  （`AbandonParatext`），公式定界符统一为 `$…$` / `$$…$$`。
- 任务表为内存实现，进程重启即失；Store 接口已预留 SQLite/Redis 替换点。
- `max_pixels` 为服务级配置，暂不支持按请求覆盖。
