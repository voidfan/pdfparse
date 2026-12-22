# mineru-api — MinerU2.5 document parsing service

Runs the MinerU2.5-Pro-2604-1.2B GGUF vision-language model on top of llama.cpp
(via the [yzma](https://github.com/hybridgroup/yzma) Go FFI bindings) and parses
PDFs/images into markdown and structured JSON.
A single-process Go service supporting three run modes: Nvidia GPU (CUDA), Apple Silicon (Metal), and pure CPU.

```
client ─multipart→ mineru-api (Go single process, :8080)
  api → jobs (task table/state machine/cancellation) → pipeline (page-by-page pipeline)
      → pdf (macOS: CoreGraphics; other platforms: go-pdfium WASM; 200 DPI, long edge ≤3500)
      → imaging (1036×1036 layout image / region crop+rotate+short edge≥28+aspect ratio≤50)
      → infer(VLM) ─┬─ "Layout Detection:"   → mineru.ParseLayout
                    │       ↓ crop
                    └─ "Text/Table/Formula/Image Analysis Recognition:"
      → mineru (OTSL→HTML, formula repair, equation_block merge, merge_prev)
      → markdown assembly + blocks JSON (real normalized bbox)
  runtime: purego dlopen libllama/libggml (CUDA/Metal/CPU variants)
```

> **Renderer choice**: macOS uses CoreGraphics by default (called through purego
> while still building with `CGO_ENABLED=0`). PDFium's WASM build does not implement
> `fpdf_sysfontinfo` and cannot use system fonts; when a PDF's Chinese font is not
> embedded (common in old journals: `/Type0 /Encoding /GBK-EUC-H` with no
> `/FontFile` in the FontDescriptor), the Chinese text renders blank and the VLM
> can only output punctuation noise. CoreGraphics uses system font fallback and
> renders such PDFs correctly. Other platforms still use PDFium; force a choice
> with `MINERU_PDF_RENDERER=pdfium|coregraphics`.

### Two-stage processing flow (aligned with MinerU / mineru-vl-utils)

1. **Render**: the PDF is rendered scaled by `dpi/72`; when the long edge exceeds `render_max_edge`,
   `max_edge/long edge` is used instead (default 200 DPI, 3500px); image inputs use the original image directly.
2. **Layout detection**: the whole page is scaled directly to 1036×1036 (aspect ratio ignored) and sent
   as `Layout Detection:`, parsing
   `<|box_start|>x1 y1 x2 y2<|box_end|><|ref_start|>type<|ref_end|>`
   (0–1000 coordinates → 0–1) along with `<|rotate_*>|>` rotation markers and `txt_contd_tgt` (merge_prev).
   Two cleanup steps follow: dedupe same-type same-angle blocks with IoU>0.9; remove
   text/equation/equation_block blocks covered ≥0.9 by a table (text inside tables is left to table recognition).
3. **Region recognition**: crop each block from the original image, rotate by angle (PIL semantics: positive angle counter-clockwise),
   pad with centered whitespace when the aspect ratio is >50, upscale proportionally when the short edge is <28; then pick the prompt
   by type (table→`Table Recognition:`, equation→`Formula Recognition:`,
   image/chart→`Image Analysis:` (must be enabled), everything else→`Text Recognition:`).
   `image_caption` is dropped when covered by image/chart/image_block; non-standalone image blocks
   (image/chart entirely inside an image_block) are skipped; blocks that are too small
   (`(w>0.1 && h>0.1) || w*h>0.01` not satisfied) are skipped.
4. **Deterministic post-processing**: OTSL→HTML, image analysis tag field classification, list_item→text,
   `[Non-Text]` placeholder cleanup, formula delimiter/double subscript/`eqqcolon`/`<`/brace repair,
   equation_block merge (multiple `\tag` degrade to parenthesized numbering), formulas wrapped in `\[ … \]`.
5. **markdown assembly**: non-empty content joined with blank lines; `merge_prev` text blocks merge into the previous
   paragraph (no space inserted at CJK boundaries).

When the layout output cannot be parsed (the model did not emit the token stream), fall back automatically to single-stage whole-page
`Text Recognition:` and record it in that page's `warnings`; the task can still complete.

## Directory structure

```
server/
├── cmd/mineru-api/        # HTTP service
├── cmd/parse-cli/         # standalone CLI (integration debugging/benchmarks)
├── internal/
│   ├── config/            # YAML + MU_* env configuration
│   ├── api/               # MinerU V1 REST layer (sync file_parse + async tasks/jobs)
│   ├── jobs/              # in-memory task table, state machine, cancellation propagation
│   ├── pipeline/          # render→two-stage layout processing→recognition→post-processing pipeline
│   ├── pdf/               # macOS CoreGraphics (system font fallback) + go-pdfium WASM (other platforms)
│   ├── imaging/           # MinerU image preprocessing: layout scaling, crop+rotate, short-edge/aspect-ratio normalization
│   ├── mineru/            # layout parsing, OTSL→HTML, formula/text repair, markdown assembly
│   ├── infer/             # inference backend abstraction; mock and yzma (-tags llamacpp)
│   ├── prompt/            # MinerU official prompts + Qwen2-VL chat template
│   ├── mdparse/           # single-stage fallback: markdown → structured blocks (deterministic parsing)
│   ├── result/            # result schema
│   └── adapters/          # cross-package wiring glue
├── deploy/docker/         # Dockerfile.cpu / Dockerfile.cuda / compose
├── scripts/               # build-mac.sh / build-linux-cpu.sh / smoke-test.sh
├── tools/gen-testdata/    # generate testdata/sample.{pdf,png}
└── testdata/
```

## Quick start (dev machine, mock backend, no model/C++ toolchain needed)

Requires Go ≥ 1.26 (declared in go.mod; GOTOOLCHAIN=auto downloads it automatically).

```bash
cd server
go test ./...                      # all unit tests (pure Go)
make run                           # start :8080 with the mock backend
./scripts/smoke-test.sh            # end-to-end smoke test (needs curl + python3)

# CLI single-file parsing
go run ./cmd/parse-cli -input testdata/sample.pdf -out /tmp/out
cat /tmp/out/full.md /tmp/out/result.json
```

## Running the real model (target machine)

### 1. Prepare the llama.cpp shared library (yzma dlopen at runtime)

```bash
cd server
# Option A (recommended): one script = download the prebuilt shared libraries matching the go.mod pin + build the binary
./scripts/build-linux-cpu.sh                 # CPU; CUDA: PROCESSOR=cuda-12 ./scripts/build-linux-cpu.sh
./scripts/build-mac.sh                       # Mac mini (Metal)
# Equivalent manual command (processor: cpu|cuda-12|cuda-13|metal|vulkan):
go run github.com/hybridgroup/yzma@v1.35.0 install --lib ./lib --processor cpu --os linux --version b12977

# Version pinning: llama.cpp v1.1.1 = build number b12977 (nightly-tag.txt of the v1.1.1 release package).
# Changing the llama.cpp version requires upgrading the yzma bindings in go.mod at the same time — the bindings
# match C structs field by field; swapping only the library or only the bindings makes llama_init_from_model
# receive misaligned arguments.
# Note: llama_decode / llama_batch_* are marked deprecated in 1.1.1 (still exported and usable);
# before the next upgrade, first confirm these symbols still exist, or switch to the llama_process / llama_batch_ext API.

# Option B: build from yzma's vendored llama.cpp sources (needs cmake + a C++ compiler)
git clone https://github.com/hybridgroup/yzma && cd yzma && make setup   # artifacts in yzma/lib/
# CUDA self-build example: cmake -B build -DBUILD_SHARED_LIBS=ON -DGGML_CUDA=ON && cmake --build build
```

### 2. Verify the model loads (P1 go/no-go)

```bash
go run ./examples/vlm/ \
  -model  /models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \
  -mmproj /models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \
  -image  some-page.png
```

### 3. Build and run this service

```bash
cd server
# Linux CPU / Mac:
./scripts/build-linux-cpu.sh        # or ./scripts/build-mac.sh (Metal)
# For CUDA, build the libraries with -DGGML_CUDA=ON, then build the Go binary the same way (CGO_ENABLED=0)

MU_MODEL_BACKEND=yzma \
MU_MODEL_PATH=/models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \
MU_MODEL_MMPROJ=/models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \
MU_MODEL_NGL=99 \
MU_MODEL_LIB_DIR=/path/to/yzma/lib \
  ./bin/mineru-api                  # the yzma backend requires a -tags llamacpp build, see Makefile
```

### Docker

```bash
# CPU
docker compose -f deploy/docker/docker-compose.yml --profile cpu up
# CUDA
docker compose -f deploy/docker/docker-compose.yml --profile cuda up
# The model is mounted as a read-only volume: -v $PWD/model:/models:ro (not baked into the image)
```

## API (compatible with MinerU V1 / 3.x)

Interface paths carry no version prefix by default (e.g. `/health`, `/tasks`); `/v1/...` is kept as an alias
for old clients. The `status_url`, `result_url`, and `links` in responses always output paths without
`/v1`. Sync and async share the same task store: `task_id` is `job_id`.
This service's `tier` is only `standard` (the default); `output_formats` supports
`markdown`, `middle_json`, `structured_content`, `zip`, while `html`/`latex`/`docx`
return 403 `feature_requires_api_key`.

### Submission methods (same for sync/async)

| Content-Type | Notes |
|---|---|
| `application/json` | Options can only go in the body; any query parameter → 400 |
| `multipart/form-data` | File field name must be `files` (repeatable); options go in the query |
| `application/octet-stream` | Must carry query `filename`; `sha256sum` optional; must carry `Content-Length` |

query options: `tier=flash|basic|standard|advanced`, `ocr_mode=auto|txt|ocr`,
`page_range=1-3,5`, `output_formats` (repeatable, default `markdown`).
Single file ≤ 200 MiB, ≤ 100 files per task, inline source ≤ 1 MiB after decoding.

JSON body:

```jsonc
{
  "files": [{
    "source": {"type": "file_id", "file_id": "file_..."},
    "page_range": "1-10"                       // optional
  }],
  "tier": "standard",                          // optional
  "ocr_mode": "auto",                          // optional
  "output_formats": ["markdown", "middle_json"] // optional
}
```

`source` discriminated union:

| type | fields | Notes |
|---|---|---|
| `file_id` | `file_id` | reuse an already uploaded/submitted file |
| `inline` | `name`, `data`(base64) | inline small files directly |
| `url` | `url` | downloaded when the task runs; https only (http requires server opt-in) |
| `local` | `path` | disabled by default, requires `allow_local_source` |

### POST /v1/file_parse (sync, V1 envelope)

> Note: `POST /file_parse` without `/v1` is the MinerU 3.x compatibility interface; both its parameters and response
> differ, see the next section.

Submits and waits for completion. query: `response_format=json|zip` (default `json`),
`wait_timeout` 1–3600 seconds (default 300). A wait timeout returns `202` + task status body;
the task keeps running in the background.

- `200` + JSON: `files[].content` inline
  `markdown` / `middle_json` / `structured_content`.
- `200` + ZIP: requires `output_formats=zip` (appended automatically when `response_format=zip`).
  A single file returns that file's zip directly (`full.md` + `middle.json` + `structured.json` +
  `images/`); multiple files give `manifest.json` + `0001/`, `0002/`…
- `409`: task `failed` / `canceled`.
- ZIP response headers: `X-MinerU-Task-Id`, `X-MinerU-Task-Status`,
  `Content-Disposition`.

### POST /file_parse (MinerU 3.x sync compatibility)

Parameters and response envelope match MinerU 3.x, so the official service can be replaced directly:

```bash
curl -X POST http://localhost:8080/file_parse \
  -F "return_md=true" -F "files=@a.pdf" -v --max-time 30
```

The request is `multipart/form-data` (query parameters not supported):

| Field | Default | Notes |
|---|---|---|
| `files` | required | file field, repeatable; missing/empty file → 400 |
| `return_md` | `true` | returns `results.<stem>.md_content` |
| `return_middle_json` | `false` | returns `results.<stem>.middle_json` |
| `response_format_zip` | `false` | returns a zip (`full.md` + `middle_json.json` + `images/`) |
| `start_page_id` / `end_page_id` | 0 / 99999 | 0-based, both inclusive; `end_page_id=99999` means through the last page |
| `return_images` | `false` | returns `results.<stem>.images` (filename → base64, matching `images/<name>` in the markdown) |
| `return_content_list` / `return_model_output` | `false` | accepted but not generated (no such key in the response, only a warn log) |

All other 3.x fields (`lang_list`, `backend`, `parse_method`, `formula_enable`,
`table_enable`, `server_url`, etc.) are accepted and ignored; unknown fields are ignored too. All files share
the same page range, and the `results` key is the filename with the extension stripped (for duplicate names the later one overwrites the earlier).

Response:

```jsonc
{
  "task_id": "job_...",
  "status": "completed",           // completed|partial|failed|canceled
  "backend": "vlm-llama-cpp",      // api.legacy_backend
  "file_names": ["a"],
  "created_at": "2026-01-01T00:00:00.000000+00:00",
  "started_at": "2026-01-01T00:00:00.000000+00:00",
  "completed_at": "2026-01-01T00:00:05.000000+00:00",
  "error": null,                   // {"type","code","message","param"} on failure/partial failure
  "status_url": "/tasks/job_...",
  "result_url": "/tasks/job_.../result",
  "version": "4.0.0",
  "results": {"a": {"md_content": "# …"}}
}
```

- All succeeded → `200`; `partial` → `200` with `error` giving the first failure reason;
  `failed` → `500`; task canceled → `409`.
- With `return_images=true`, an extra `results.<stem>.images` is output:
  `{ "<filename>": "<base64>" }`, where filenames match `![](images/<filename>)` in the markdown.
- An invalid request itself (missing file, invalid field, file over the limit, etc.) → `400`/`413` +
  V1 error envelope (`{"error":{...,"code":...}}`).
- Model/parse exceptions, per-page timeouts, etc. are written to the file-level `error` and folded into the top-level `error`;
  they are never silently swallowed.
- The wait limit is controlled by `api.legacy_wait_timeout`; `0` means wait until the task finishes
  (a client disconnect does not interrupt the background task).

### POST /tasks (async; `/v1/tasks` is an alias)

`202`:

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

- `GET /tasks/{task_id}` → `200` task status; after completion `page_range` is replaced with
  the actual parsed range, and `output_files` gives each artifact's `file_id`.
- `DELETE /tasks/{task_id}` → cancel: `200` returns canceled;
  already terminal → `409 job_already_terminal`.
- `GET /tasks/{task_id}/result?response_format=json|zip`:
  `200` result (`files[].content` inline markdown/JSON); not finished → `202` + status body;
  `failed`/`canceled` → `409`.

`/parse/jobs` offers the same capabilities (responses use `job_id`, links point to
`/parse/jobs/{job_id}`): `POST` creates, `GET` lists, `GET` single, `DELETE` cancels.

### Uploads and files

Large files can go through upload first:

1. `POST /uploads`
   `{"filename":"a.pdf","bytes":123,"mime_type":"application/pdf"}`
   (optional `purpose=parse|input_image`, `expires_after={anchor,seconds}`,
   TTL 3600–2592000 seconds) → `status=pending` + `upload_url`.
2. `PUT /uploads/{id}/content`, with `Content-Type` per the response's `upload_headers`.
3. `POST /uploads/{id}/complete` → `status=completed` + `file` object.
4. When submitting a task use `{"type":"file_id","file_id":"file_..."}`.

`GET /uploads/{id}` queries; `POST /uploads/{id}/cancel` cancels.
`GET /files`, `GET /files/{id}`, `DELETE /files/{id}`;
`GET /files/{id}/content` only allows downloading parse artifacts (source files → 403).

### Status and errors

- Task: `queued|running|completed|partial|failed|canceled`
- File: `queued|running|completed|failed`
- Upload: `pending|completed|cancelled|expired`

Error envelope:

```json
{"error":{"type":"invalid_request_error","code":"invalid_page_range","message":"…","param":"files.0.page_range"}}
```

Common codes: `invalid_request`, `invalid_page_range`, `unsupported_output_format`,
`unsupported_source`, `file_hash_mismatch`, `upload_size_mismatch`,
`feature_requires_api_key`(403), `job_not_found|file_not_found|upload_not_found`(404),
`job_already_terminal`(409), `file_too_large`(413), `engine_dead`/`server_shutting_down`(503).

Task-level exceptions are always visible:

- On each file failure `files[].error` gives `{type, code, message}`;
- The top-level `error` in the task status body summarizes the first failed file (message prefixed with the filename);
  it is emitted for both `partial`/`failed` and never silently swallowed;
- Unreadable sources (nonexistent file_id, URL download failure, nonexistent local path),
  unsupported formats, timeouts (`parse_timeout`), model/render exceptions (`engine_error`)
  all map to the envelope above; a timeout on the sync `/v1/file_parse` request returns `202` + the current status
  (including errors of files already completed), and the background task keeps running.

### Other endpoints

- `GET /health`: `200 {"status":"ok","version":"4.0.0","features":{…}}`;
  engine unavailable → `503`.
- `GET /models`, `GET /models/{model}`: virtual model `mineru-4.0.0`.
- `GET /tiers`: `standard`.
- `GET /usage`: cumulative files/pages for this process and the quotas.

## Configuration

`config.example.yaml` has commented examples for every key. Precedence: defaults < YAML (`-config` or `MU_CONFIG`) < `MU_*` environment variables.

| Environment variable | Default | Notes |
|---|---|---|
| `MU_SERVER_PORT` | 8080 | listen port |
| `MU_SERVER_READ_TIMEOUT` | 10m | request body read timeout (supports 200MiB uploads) |
| `MU_SERVER_READ_HEADER_TIMEOUT` | 10s | request header read timeout |
| `MU_SERVER_IDLE_TIMEOUT` | 120s | keep-alive idle timeout |
| `MU_SERVER_SHUTDOWN_TIMEOUT` | 60s | upper bound for graceful shutdown waiting on task exit |
| `MU_SERVER_JANITOR_INTERVAL` | 10m | expired file/task cleanup interval |
| `MU_SERVER_MAX_UPLOAD_MB` | 200 | per-file limit (V1 default 200 MiB) |
| `MU_SERVER_WAIT_MAX_PAGES` | 3 | kept for compatibility (V1 sync waits are controlled by `wait_timeout`) |
| `MU_SERVER_MAX_FILES_PER_JOB` | 100 | per-task file count limit |
| `MU_SERVER_MAX_CONCURRENT_JOBS` | 1 | number of parse tasks running at once (the rest queue) |
| `MU_SERVER_MAX_QUEUED_JOBS` | 100 | queued + running task limit; returns 429 when full |
| `MU_SERVER_JOB_TIMEOUT` | 60m | total per-task timeout (timeout status `job_timeout`) |
| `MU_SERVER_FILE_RETENTION_HOURS` | 24 | file/task retention period |
| `MU_SERVER_ALLOW_HTTP_SOURCE` | false | allow `url` sources to use http:// |
| `MU_SERVER_ALLOW_LOCAL_SOURCE` | false | allow `local` sources (use with care inside containers) |
| `MU_API_MAX_JSON_BODY_MB` | 256 | JSON request body limit |
| `MU_API_MAX_INLINE_MB` | 1 | `inline` source limit after decoding |
| `MU_API_MAX_PAGES_PER_FILE` | 1000 | max selected pages per parse (enforced before parsing; page_range subsets are limited too) |
| `MU_API_DEFAULT_WAIT_TIMEOUT` | 300s | default wait for `/v1/file_parse` |
| `MU_API_MAX_WAIT_TIMEOUT` | 3600s | maximum allowed `wait_timeout` |
| `MU_API_LEGACY_WAIT_TIMEOUT` | 0 | 3.x `/file_parse` wait limit; 0 = wait forever |
| `MU_API_LEGACY_MAX_PAGE_ID` | 99999 | 3.x `end_page_id` upper bound (0-based, also serves as the "up to the end" sentinel) |
| `MU_API_LEGACY_BACKEND` | vlm-llama-cpp | 3.x response `backend` field |
| `MU_API_MAX_FORM_FIELD_BYTES` | 65536 | 3.x multipart limit for a single scalar field |
| `MU_API_UPLOAD_TTL` / `MU_API_MAX_UPLOAD_TTL` | 1h / 720h | upload session default/max validity |
| `MU_API_URL_FETCH_TIMEOUT` | 60s | `url` source download timeout |
| `MU_API_FILE_LIST_DEFAULT_LIMIT` / `MU_API_FILE_LIST_MAX_LIMIT` | 100 / 1000 | `GET /files` pagination |
| `MU_API_JOB_LIST_DEFAULT_LIMIT` / `MU_API_JOB_LIST_MAX_LIMIT` | 20 / 100 | task list pagination |
| `MU_MODEL_BACKEND` | mock | `mock`\|`yzma` |
| `MU_MODEL_PATH` / `MU_MODEL_MMPROJ` | — | main model / mmproj GGUF paths |
| `MU_MODEL_LIB_DIR` | empty | llama.cpp shared library directory |
| `MU_MODEL_NGL` | 0 | GPU offload layers (set 99 for CUDA/Metal) |
| `MU_MODEL_THREADS` | 4 | CPU threads |
| `MU_MODEL_CTX_SIZE` / `MU_MODEL_MAX_TOKENS` | 16384 / 8192 | context / generation limit; `ctx_size` is split evenly across `n_batch_slots` sequences |
| `MU_MODEL_TEMP` | 0.0 | sampling temperature |
| `MU_MODEL_N_UBATCH` | 2048 | llama.cpp physical batch size (upper bound for prefill of vision tokens in one go; 0 = library default 512) |
| `MU_MODEL_FLASH_ATTN` | auto | flash attention: `auto`\|`on`\|`off` |
| `MU_MODEL_N_BATCH_SLOTS` | 4 | multi-sequence batching slots (llama `n_seq_max`): tokens from multiple blocks/pages are merged into one `llama_decode`; 1 = disable batching |
| `MU_MODEL_KV_UNIFIED` | false | all sequences share one KV block; the batching budget is computed assuming "exclusive per sequence", keep false |
| `MU_MODEL_RESCUE` | true | rescue context: requests that don't fit in the main context (exceeding `ctx_size/n_batch_slots`) rerun once exclusively, preserving content; can be disabled when memory is tight |
| `MU_MODEL_RESCUE_CTX` | 0 | rescue context `n_ctx`; 0 = same as `ctx_size` |
| `MU_MODEL_LLAMA_LOG` | false | enable llama.cpp's own logs (turn on temporarily when diagnosing KV allocation failures) |
| `MU_INFERENCE_CONCURRENCY` | 4 | in-flight recognitions; the yzma backend converges automatically to `n_batch_slots` |
| `MU_INFERENCE_PER_PAGE_TIMEOUT` | 300s | per-page timeout |
| `MU_INFERENCE_MAX_PIXELS` | 1073296 | 1036×1036 pixel budget |
| `MU_INFERENCE_PROMPT_RESERVE` | 2048 | headroom in `ctx_size` reserved for prompt/vision tokens |
| `MU_INFERENCE_MAX_INPUT_PIXELS` / `MU_INFERENCE_MAX_IMAGE_DIMENSION` | 50,000,000 / 30,000 | input image decoding limits (protection against decompression bombs) |
| `MU_INFERENCE_PDF_INSTANCE_TIMEOUT` | 30s | timeout for acquiring a pdfium WASM instance (PDFium renderer only) |
| `MU_INFERENCE_PDF_POOL_MIN_IDLE` / `_MAX_IDLE` / `_MAX_TOTAL` | 1 / 2 / 2 | pdfium instance pool size (PDFium renderer only) |
| `MINERU_PDF_RENDERER` | auto | renderer override: `pdfium` / `coregraphics`; defaults to CoreGraphics on macOS and PDFium on other platforms |
| `MU_PIPELINE_RENDER_PREFETCH` | 2 | number of pages prefetched for rendering |
| `MU_PIPELINE_RUN_CONCURRENCY` | 2 | max tasks running at once (queue instead of overwhelming the render pool) |
| `MU_PIPELINE_PAGE_CONCURRENCY` | 2 | pages processed concurrently within one task: layout detection of the next page overlaps with recognition of the current page, so batched decoding has work to do |
| `MU_PIPELINE_TWO_STAGE` | true | MinerU two-stage flow (layout detection→region recognition); false = whole-page single stage |
| `MU_PIPELINE_RENDER_DPI` | 200 | PDF render DPI (MinerU default 200) |
| `MU_PIPELINE_RENDER_MAX_EDGE` | 3500 | upper bound for the long edge of the rendered image in px |
| `MU_PIPELINE_LAYOUT_IMAGE_SIZE` | 1036 | layout detection input edge length (scaled directly, aspect ratio ignored) |
| `MU_PIPELINE_MIN_IMAGE_EDGE` | 28 | lower bound for the short edge of region crops (upscaled proportionally when smaller) |
| `MU_PIPELINE_MAX_IMAGE_EDGE_RATIO` | 50 | max aspect ratio of region crops (padded with centered whitespace when exceeded) |
| `MU_PIPELINE_IMAGE_ANALYSIS` | true | enable `Image Analysis:` for image/chart: charts output a `<details>` data table, image blocks output `![](images/<sha256>.jpg)` |
| `MU_PIPELINE_IMAGE_ANALYSIS_IMAGES` | false | whether plain `image` blocks also go through image analysis; by default only `chart` is analyzed, so the small model doesn't hallucinate decorative photos into text |
| `MU_PIPELINE_INCLUDE_CHART_DETAILS` | false | whether chart `<details>` data enters the markdown; when false it is still kept in structured_content/middle_json |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_EDGE` | 0 | lower bound for the short edge of chart crops (0 = reuse `min_image_edge`); upscaling improves tick recognition on small charts at the cost of speed |
| `MU_PIPELINE_IMAGE_ANALYSIS_MARGIN` | 0 | chart crop expansion ratio (e.g. 0.02 = expand 2% on each side), to catch axes/legends cut off by the layout box |
| `MU_PIPELINE_LAYOUT_DEDUP_IOU` | 0.9 | IoU threshold for deduping layout blocks of the same type |
| `MU_PIPELINE_INTERNAL_BLOCK_RATIO` | 0.9 | removal threshold for the fraction covered by a table (text/equation) |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_SIZE` | 0.1 | minimum block short edge for image analysis (normalized) |
| `MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_AREA` | 0.01 | minimum block area for image analysis (normalized) |
| `MU_LOG_LEVEL` / `MU_LOG_FORMAT` | info / text | logging |

## Platform matrix

| Platform | llama.cpp library | Build | Notes |
|---|---|---|---|
| Linux CPU | `yzma install` CPU build or cmake self-build | `CGO_ENABLED=0 go build` | Docker: Dockerfile.cpu |
| Linux CUDA | `-DGGML_CUDA=ON` or the prebuilt CUDA build | same as above | Docker: Dockerfile.cuda, `--gpus all` |
| macOS Metal | `make setup` (Metal automatic) or prebuilt | same as above | scripts/build-mac.sh; do not use Docker (no Metal in containers) |
| Windows | — | development/testing only (mock) | the yzma backend cannot run without a C++ toolchain |

Resource estimate: weights 0.4GB + mmproj 0.7GB + activations; GPU ~2–3GB VRAM (ngl=99), CPU ~2GB RAM.

## Throughput tuning (multi-sequence batching)

When the 1.2B model decodes token by token it is almost entirely waiting on weights/memory bandwidth, leaving compute idle. The backend distributes "multiple in-flight requests"
across different sequences (llama `n_seq_max`) and packs the next token of every active sequence into **one** `llama_decode` per step,
amortizing the weight reads. Relevant parameters:

| Parameter | Default | Effect |
|---|---|---|
| `model.n_batch_slots` | 4 | number of batching slots = requests decoding at the same time; `1` disables batching |
| `model.ctx_size` | 16384 | split evenly into per-slot budgets (16384/4=4096 prompt+generation) |
| `inference.concurrency` | 4 | in-flight recognitions; the yzma backend converges automatically to `n_batch_slots` |
| `pipeline.page_concurrency` | 2 | pages processed in parallel within a task: next-page layout detection overlaps current-page recognition |
| `model.n_ubatch` | 2048 | prefill physical batch size (a whole 1036² layout image in one prefill) |

- Batching only pays off when **multiple requests are in flight**: tune `concurrency` and `n_batch_slots` in the same direction,
  otherwise the semaphore serializes requests.
- Observing: with `MU_LOG_LEVEL=debug`, each recognition prints one `yzma recognize` line (`prompt_tokens`/
  `gen_tokens`/`prefill_ms`/`total_ms`), and the page-level `page processed` gives `layout_ms`/
  `recognize_ms`.
- Generation hitting the per-sequence budget logs `yzma output truncated at per-sequence budget` (output truncated at the budget,
  and the page records an `output truncated (backend resource limit)` warning — content is not silently dropped);
  in that case raise `ctx_size` or lower `n_batch_slots`. This case does **not** go to rescue:
  a request needing that much output runs slower when rerun with the whole context and is likely to drag the page past `per_page_timeout`
  — and a page timeout fails the whole document, so keeping half is better than voiding the entire job. Only an `rc=1` failure goes to rescue.
- Roll back to per-request decoding: `MU_MODEL_N_BATCH_SLOTS=1` (together with `MU_INFERENCE_CONCURRENCY=1`);
  when you suspect flash-attn affects quality or speed, `MU_MODEL_FLASH_ATTN=off`; when VRAM is tight,
  `MU_MODEL_N_UBATCH=512`.
- Batching changes the GEMM/batch shape, and in extreme cases greedy sampling may differ from per-request decoding by
  **individual tokens**. When quality matters, compare `parse-cli` output against per-request decoding once.

### Stability: failures no longer propagate upward

The principle is **failures don't spill over**: one decode failing should not fail a block; one block failing should not fail the whole page;
one page failing should not void the dozens of pages already computed. By layer:

| Layer | Trigger | Behavior | Log |
|---|---|---|---|
| Backend self-heal | prefill/decode rc=1 | first do fault isolation (see below); only if isolation can't reach a conclusion, clear the whole KV and re-queue in-flight requests for prefill (at most 2 times per request) | `kv exhausted for a single sequence; isolating it` / `kv cache exhausted; cleared cache and re-queued request` |
| Rescue context | still rc=1 at the same position after restart (or KV clear failed, or isolation decides this one doesn't fit by itself) | hand to a second context with `n_seq_max=1` to rerun exclusively (the whole `ctx_size` is its budget), preserving content intact | `request queued for rescue context` / `request rescued in dedicated context` |
| Backend degrade | rescue unavailable (not enabled / creation failed / also doesn't fit) | return the **part of the text already generated** + `infer.ErrPartialOutput` instead of an error | `rescue failed; returning partial output` / `kv cache unrecoverable; returning partial output` |
| Block | a single region recognition errors | that block's content is left empty, other blocks still produce output | `block recognition failed` |
| Block | backend returns only half | keep the half content + page warning `... output truncated (backend resource limit)` | — |
| Page | all regions of the page fail | leave the page empty + warning `page failed: ...`, continue with other pages | `page failed; leaving it empty and continuing` |
| Page | page timeout / render failure | terminate the whole document (the render pool or backend is already unusable; continuing only produces more bad pages) | `page N exceeded per_page_timeout` |
| Task | failed pages > `max(2, 10% of pages)` or all pages failed | mark `failed`, with the first failed page and reason in the error message | `task failed` |

When bad pages are tolerated the task is still `succeeded`: bad pages take a slot in `result.pages[]` (`markdown` empty,
`warnings` explains why), and the first entry in `meta.warnings` is a summary (`N of M pages failed and were left empty
(first: page X: ...)`). **Clients must read warnings**, otherwise they will assume the parse is complete; the 3.x compatibility interface
(`/file_parse`) does not return warnings, so they are only visible in server logs via
`page failed; leaving it empty and continuing` / `parse finished with failed pages`.

A single recognition failure is still retried once (`vlm recognize failed; retrying once`); partial output is not retried —
retrying cannot recover the truncated tail, it only spends another prefill. Task table `failed` is terminal, and resubmitting restarts from page 1,
so the table above prefers "a little less content" over "the whole thing fails".

#### Locating KV exhaustion (`decode failed rc=1`)

`rc=1` is llama.cpp's **NoKvSlot**: in the prepare phase `llama_decode` cannot find a KV cell
for this batch of tokens. Key point: **it is a whole-batch failure** (`llama-context.cpp` returns directly on
`FAILED_PREPARE`, so none of the batch's tokens are decoded), so one failure prints a dozen `yzma decode failed` lines at once,
of which only **one** is the culprit — the one with the largest `pos` in the log; the rest are merely collateral.

Troubleshooting experience (measured): on failure the summed `pos` of all sequences often only accounts for 20%–25% of ctx
(e.g. `pos=70/169/227/3185`, totaling ~3.7k / 16384), so **it is not capacity being full but allocation failing**;
the same request reproduces reliably at the same position. `yzma decode failed` includes each sequence's
`prompt_tokens`/`gen_tokens`/`budget`/`kv_pos_max` and `kv_unified`/`kv_can_shift`,
so judge the direction first: if `kv_pos_max` is far below `budget` yet rc=1, the problem isn't that request itself not fitting.

##### Position count ≠ KV cell count: image requests used to over-count the budget (fixed)

MinerU2.5 uses the Qwen2.5-VL architecture with M-RoPE: `mtmd_image_tokens_get_n_pos()`
(`mtmd.cpp`) returns `max(nx, ny)` for `MTMD_POS_TYPE_MROPE`, while the KV cells an image occupies
are `n_tokens()` = `nx*ny`. `mtmd-helper` adds this "position count" to `n_past`, so an
image-bearing request **cannot see the real cell usage after prefill**.

Computing with this project's preprocessing sizes (one visual token per 28 px): layout detection input 1036×1036 →
37×37 = **1369 cells, only 37 positions**; cropping a 728×1036 page → 26×37 = 962
cells, positions still 37. The old code treated `nPast` (position count) as cell usage when computing the generation budget, so each image
request under-counted by 900–1300 cells — far exceeding `kvReserve` (512) — so **any request whose output exceeded
`4096 - image cells` (about 2700–3200 tokens) necessarily hit rc=1**: in the logs long blocks were hit at
`gen=3209` / `3247` / `3627`, exactly matching the few hundred to one thousand-plus cells taken by different images;
while `budget` was still an inflated number like `52 + 8192`, so stuck detection / restart / rescue were all triggered and page time spiked to 90s+.

Now after prefill the budget is computed with `chunksCells()` (accumulating each chunk's `InputChunkGetNTokens`, i.e. the real
cell count), and `prompt_cells` is logged. This was **our own accounting error**, not a llama.cpp
capacity problem: after the fix the same request is only truncated when it genuinely exceeds the budget, and no longer creates an
rc=1/restart/rescue storm. Generation positions still continue from `n_past` (position count) — positions and cells are two
different counters and must not be mixed.

Hardening already done:

1. **Reserved headroom**: per-sequence budget = `(llama.NCtx - 512) / n_batch_slots`, with the total across sequences not exceeding
   `ctx_size - 512` (previously computed fully as `ctx_size / slots`, with zero headroom).
2. **Exclusive KV per sequence**: `kv_unified=false` (default). The batching budget model is "each sequence owns
   `ctx_size/slots`"; when sharing one KV block, multiple sequences contend for the same cells, allocation advances from a ring head,
   and one long sequence's cells fragment the space ahead of the head — this shows up as "the cache is only a quarter used
   yet NoKvSlot is reported". The startup log prints the effective `n_seq_max` / `n_ctx_seq` (both real values queried back via
   `llama_n_seq_max` / `llama_n_ctx_seq`, not the requested values) / `kv_unified` /
   `kv_can_shift`.
3. **Reclaim verification**: after `llama_memory_seq_rm`, re-check with `llama_memory_seq_pos_max` that the sequence is really
   empty; leftovers log `kv cells survived seq_rm ... need_clear=true` and a full clear happens when idle
   (allowed only the first 2 times, so that a mismatch in detection criteria doesn't clear on every request).
4. **Fault isolation (don't implicate the batch)**: after rc=1, first determine whether it can be concluded that "this one alone doesn't fit" —
   its `pos` is close to the per-sequence budget, or it is clearly the largest (≥ twice the second largest). If so, hand **only
   it** to rescue/degrade, release its slot, and then **retry this decode batch as-is**: other sequences keep the tokens already
   generated and their KV, with no need to clear the cache, redo the vision encoding, or rerun the same generation
   (measured: a 3000-token long block used to waste two rounds ≈ 20s under the old logic before rescue). Only when it cannot be
   determined does it take the "clear + re-queue everything" path; at most 2 isolations per failure, to avoid mistaking a whole-cache problem
   for a string of long blocks. Isolation relies on "positions only advance after a successful decode" (`decodeStep`'s
   `batchPos`): on failure `sl.pos` doesn't move, and the retry puts the same token back at the same position, leaving no holes in the KV.
5. **Self-heal + degrade**: see the first five rows of the table above.
6. **Account by KV cell**: generation budget = per-sequence budget − the number of **cells** actually occupied by prefill
   (`chunksCells()`), not − the `n_past` position count; under M-RoPE the two differ for images by
   `nx*ny - max(nx,ny)`, see the previous section. The log gives both `prompt_tokens` and `prompt_cells`.
   When the budget runs out it returns half via `infer.ErrPartialOutput`, and the pipeline records an
   `output truncated (backend resource limit)` warning for that page — incomplete content is no longer silent.
   Requests whose prompt itself exceeds the per-sequence budget don't error out but go straight to the rescue context (which has the whole
   `ctx_size` available); when rescue is unavailable it returns partial success.

#### Physical upper bound of the per-sequence budget and the rescue context

With `kv_unified=false`, llama.cpp **splits `n_ctx` per sequence**:
`n_ctx_seq = n_ctx / n_seq_max` (`llama-context.cpp`), each segment `kv_size = n_ctx_seq`.
So with `ctx_size=16384, n_batch_slots=4` the physical upper bound for a single request is exactly 4096 (our budget
3968) — a request exceeding it hits `rc=1` at the same position no matter how many times it restarts in the main context;
retrying itself cannot possibly succeed. Another class of rc=1 (fragmentation/reclaim issues) can also leave a request stably stuck at a much smaller position.

In both cases the right way out is "switch to a bigger, clean KV": `model.rescue`
(on by default) **lazily creates** a second context on first need (same model weights, `n_seq_max=1`,
`n_ctx_seq` = the whole `ctx_size`), letting such requests rerun exclusively:

- **Trigger**: restart budget exhausted or judged stuck (stable rc=1 at the same position), the whole KV clear failed, or
  fault isolation decides "this one doesn't fit by itself" (`pos` close to the per-sequence budget / clearly the longest) — the latter no longer
  wastes two restarts and goes straight to rescue. Also, when the **prompt itself** (a large image occupies `nx*ny`
  cells under M-RoPE) exceeds the per-sequence budget, it also goes straight to rescue instead of leaving the block empty.
- **Not touched outside the triggers**: generation hitting the per-sequence budget (`output truncated at per-sequence budget`)
  does not go to rescue — such requests need a very long output by nature, rerunning takes longer, and is likely to overrun the page-level timeout (a page timeout
  fails the whole document); half content + a warning is the better outcome.
- **Cost**: about an extra 0.5 GB KV (16k context) + compute shared with the main path; allocated only when really needed;
  when memory is tight use `MU_MODEL_RESCUE=false` (falls back to partial success) or `MU_MODEL_RESCUE_CTX=8192`.
- **Throttling**: rescue is not started when less than `15s` remains in the request ctx; while rescue is in progress it wraps up and returns
  half when less than `2s` remains. Both are to avoid dragging the page past `per_page_timeout`.
- **Doesn't block the main path**: rescue runs in its own goroutine + its own context; the main scheduler keeps batching (compute
  is shared, so main-path decoding slows down during rescue); both share the mtmd vision encoder, which
  is serialized with a mutex (preemption only happens in rare prefill windows).
- **Fallback**: rescue creation failure (usually insufficient memory) is logged once and then degrades directly; on rescue failure it
  returns the longer of the main-path/rescue content + `ErrPartialOutput`, never worse than not rescuing.
- Rescue requests' `max_tokens` is not limited by the per-sequence budget (still constrained by `model.max_tokens`).

If it still reproduces, troubleshoot/work around in this order:

| Action | Reading |
|---|---|
| Check whether `kv exhausted for a single sequence; isolating it` appears | means the failure was localized to one long output and other requests weren't implicated (no more whole-batch rerun) |
| Check whether `request rescued in dedicated context` appears | yes → content preserved, just slower; frequent occurrences mean `ctx_size/n_batch_slots` is set too small |
| Run one page with `MU_MODEL_LLAMA_LOG=true` | capture llama.cpp's raw `n_ctx_seq` / `kv_size` / `failed to find a slot` lines |
| `MU_MODEL_LLAMA_LOG=true LLAMA_KV_CACHE_DEBUG=1` | `find_slot` prints each KV segment's `used/head/size` every time (`stream[3], used=4096, head=..., size=4096`) — directly see which segment is full and whether `size` is the expected `n_ctx_seq` |
| `MU_MODEL_N_BATCH_SLOTS=1` | still reproduces with a single sequence only → unrelated to multiple sequences; it is a single-sequence KV reclaim problem |
| `MU_MODEL_CTX_SIZE=24576` | raise the per-sequence budget (6016 per sequence), so rescue triggers less |
| `MU_MODEL_N_BATCH_SLOTS=3` | 5290 per sequence, trading a bit of batching scale for headroom |
| Some `"\nImage Analysis:"` always runs to the full generation budget (`gen_tokens` 3k–8k, `chars` 20k+) | may be a genuinely huge table (`<details>` data table), or greedy decoding repeating (upstream has "repeated rows/mermaid repetition" detection, not ported here). First check `chars` of `yzma recognize` in the debug log: clear repetition means the latter; `MU_MODEL_CTX_SIZE=24576` (6016 per sequence) gives enough budget, or turn off `MU_PIPELINE_IMAGE_ANALYSIS` |

## Testing and verification

```bash
go test ./...                 # full pure-Go unit tests (mock/WASM both run locally)
./scripts/smoke-test.sh       # end-to-end smoke test against a running service
go test -tags llamacpp ./...  # compile check including the yzma backend (needs shared libraries to run)
```

- `parse-cli -backend yzma` for first-run validation on the target machine and quality comparison (against official mineru vlm-http-client).
- Real-model quality/performance benchmarks (per-page latency, RAM/VRAM) are backfilled into this README during P1.

## Known boundaries

- Differences from MinerU upstream (do not affect the main flow):
  - No table pixel mask before table region recognition (upstream `mask_table_contents` paints text
    inside tables white, relying on PIL cascading operations; not ported here).
  - Formula depth heuristics (`equation_big`, `equation_left_right` nested-ratio judgment)
    and image analysis repetition detection (mermaid/repeated table rows) are not ported; only syntax repair is kept.
  - This service carries only the VLM path (equivalent to OCR mode); headers/footers/page numbers etc. are uniformly hidden in post-processing
    (`AbandonParatext`) and no longer take the txt mode's `not_extract_list` branch.
- When layout detection output cannot be parsed, fall back to whole-page `Text Recognition:`; then blocks' `bbox`
  is null (derived from markdown parsing), and it is noted in that page's `warnings`.
- `image`/`chart` block output aligns with MinerU renderer DEFAULT mode: first write the image reference
  `![](images/<sha256>.jpg)`, then wrap the chart recognition result in
  `<details><summary>line</summary>…</details>`. Image assets are written into the `images/` directory along with the ZIP artifacts
  (for batch tasks `0001/images/…`); `parse-cli -out` also writes them to disk.
  After disabling `MU_PIPELINE_IMAGE_ANALYSIS` the image analysis model is no longer called, but image references are still output.
- Markdown rendering aligns with upstream: `doc_title`/`title`/`paragraph_title` are output as
  `# Title`, and auxiliary blocks such as headers/footers/page numbers/sidebars/footnotes are hidden by default
  (`AbandonParatext`); formula delimiters are uniformly `$…$` / `$$…$$`.
- The task table is in-memory and lost on process restart; the Store interface already reserves SQLite/Redis replacement points.
- `max_pixels` is a service-level configuration and cannot be overridden per request yet.