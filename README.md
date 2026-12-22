# MinerU2.5 Document Parsing Service (macOS / Metal)

A local PDF parsing service built on llama.cpp and yzma. It runs natively on Apple Silicon — no Docker, because containers cannot access the Metal GPU. A single process performs layout detection, region recognition, and Markdown/JSON assembly.

## Current status

- Service: `http://127.0.0.1:8188` (default `deployMac.sh` port; override with `HOST_PORT`). `/health` returns 200.
- Inference stack: llama.cpp **v1.1.1** (prebuilt build `b12977`, ggml 1.2.0) + yzma **v1.35.0** (Go FFI bindings).
- Model: `MinerU2.5-Pro-2605-1.2B` (494M parameters; Q8_0 main model ~514 MB, mmproj ~677 MB).
- Metal: all 25/25 layers offloaded to `MTL0` (Apple M4), including the output layer; KV cache 192 MiB, compute buffer 1231 MiB. Flash attention, Metal fusion, graph optimization, and residency sets are all enabled.
- Context: `n_ctx=16384`, `n_batch_slots=4` → 3968 tokens per sequence; `n_batch = n_ubatch = 2048`.
- Shared libraries live in `server/lib` (macOS arm64, ~17 MB). They are downloaded on the first `build` and reused afterwards.

## Start / stop

```bash
./deployMac.sh up        # build if needed, start in the background, wait for /health
./deployMac.sh fg        # run in the foreground; Ctrl-C to stop
./deployMac.sh restart
./deployMac.sh down
./deployMac.sh logs      # follow logs
./deployMac.sh status
./deployMac.sh doctor    # check environment, libraries, model, and port
```

Common environment variables: `HOST_PORT=8188`, `LIBDIR=server/lib`, `MODEL_DIR=<directory containing the gguf>`, `MU_LOG_LEVEL=debug`. All other `MU_*` variables are passed through to the service.

## Measured results (2026-12-16, M4 / Metal / current configuration)

| Scenario | Time | Notes |
|---|---|---|
| `a.pdf`, 5 pages, full parse | **67.2 s** | Per-page wall time 29–62 s; layout call 25–35 s/page; 15,044 characters output |
| Single page (a.pdf pages 1 / 2, HTTP) | **22.4 s (first) / 16.6 s (warm)** | End-to-end, including render, layout, recognition |
| Same file + same page range repeated | **0.01 s** | Served from the result cache keyed by file hash + page range; no inference |
| Multi-input: 2 files, 1 page each, one request | **27.7 s** | Both files completed |
| Minimal synthetic page (sample.png) | ~6.6 s | Only 80 characters of output; the layout call dominates |

Quality: output is unchanged from before the 1.1.1 upgrade (headings, authors, abstract, formulas, and table structure are correct), with no truncation or garbled text; no `decode failed` in the logs.

## Usage

### 1. MinerU 3.x compatible API (simplest)

```bash
curl -sS -X POST http://127.0.0.1:8188/file_parse \
  -F "return_md=true" \
  -F "files=@a.pdf" \
  -o a-result.json \
  -w 'HTTP %{http_code}, %{time_total}s\n'

python3 -c "import json; d=json.load(open('a-result.json')); print(d['results']['a']['md_content'])"
# or with jq: jq -r '.results.a.md_content' a-result.json
```

The result key is the file name without its extension. The legacy endpoint waits until parsing completes by default.

### 2. Specific page range / middle_json

```bash
curl -sS -X POST http://127.0.0.1:8188/file_parse \
  -F "return_md=true" \
  -F "return_middle_json=true" \
  -F "start_page_id=0" \
  -F "end_page_id=2" \
  -F "files=@a.pdf" \
  -o a-pages.json \
  -w 'HTTP %{http_code}, %{time_total}s\n'
```

Pages are 0-based and the range is inclusive; `end_page_id=99999` means "through the last page".

### 3. ZIP output

```bash
curl -sS -X POST http://127.0.0.1:8188/file_parse \
  -F "response_format_zip=true" \
  -F "files=@a.pdf" \
  -o a.zip \
  -w 'HTTP %{http_code}, %{time_total}s\n'

unzip -o a.zip -d a_out && ls -R a_out
```

Single-file ZIP: `full.md`, `middle_json.json`, `structured_content.json`, and `images/` when the document has images. Multi-file ZIP: `manifest.json` plus `0001/`, `0002/`, …

### 4. V1 API (synchronous, JSON envelope)

```bash
curl -sS -X POST "http://127.0.0.1:8188/v1/file_parse?response_format=json&wait_timeout=600&output_formats=markdown" \
  -F "files=@a.pdf" \
  -o a-v1.json \
  -w 'HTTP %{http_code}, %{time_total}s\n'

python3 -c "import json; d=json.load(open('a-v1.json')); print(d['files'][0]['content']['markdown'])"
```

Add `&output_formats=middle_json` for middle JSON; use `response_format=zip&output_formats=zip` for a ZIP.

### Notes

- Multiple files: repeat `-F "files=@b.pdf"`; the page range applies to every file in the request.
- Single-file limit: 200 MiB. `wait_timeout` maxes out at 3600 seconds. If V1 times out it returns 202 plus the job status, and the job keeps running in the background.
- Debugging: drop `-o` or add `-i` to see the response body. Check `curl -i http://127.0.0.1:8188/health` first.
- Async API: `POST /v1/tasks` creates a job, `GET /v1/tasks/{id}` polls it. See `server/README.md` for details.

## Performance notes

Tuning that was tested:

- **Batch slots 4 → 8 (context raised to 32768 to keep 4096 per sequence)**: the same 5-page PDF only went from 67.2 s to 65.2 s (64.2 s with `page_concurrency=8`) — **+3–5%**, while KV memory doubled. Reverted to 4 / 16384.
- Reason: on Metal, small batches go through the `mul_mv` path, and per-step time grows almost linearly with the number of sequences. Extra sequences do not amortize the per-row weight reads. The bottleneck is not bandwidth (measured effective bandwidth was ~6% of peak) but the **per-row matvec work**.

Next candidates (not implemented):

1. **Q4_K_M weights**: directly reduces bytes read per row; expected 1.3–1.6× decode. Requires an A/B on formula and table quality.
2. **Pixel cap for two-stage crops**: large text blocks are currently sent at full 200-DPI size, inflating vision tokens; the single-stage path already caps at 1036².
3. **mtmd `image_max_tokens`**: limits vision tokens for page images; must be validated for small text and layout quality.

## Known behavior

- By default only charts get image analysis. Text inside ordinary screenshots/photos is **not** extracted; only captions and image references are kept. Set `MU_PIPELINE_IMAGE_ANALYSIS_IMAGES=true` if a knowledge base depends on text inside screenshots.
- The result cache is keyed by file hash + page range, so identical requests return the previous result (0.01 s). Use a different page or file when measuring real latency.
- A request that exceeds the per-sequence budget (3968) first gets a dedicated rescue context; if it still does not fit, the service returns a partial result and records `partial` / `truncated` in the response and logs instead of failing the whole document.
- Shared libraries and bindings must stay in lockstep: llama.cpp `b12977` matches yzma `v1.35.0`. When upgrading, update `go.mod`, `LLAMA_UPSTREAM`, and `YZMA_PIN` together — otherwise struct layouts silently mismatch (no error, only wrong values).

See [`server/README.md`](server/README.md) for the full parameter reference, architecture, and troubleshooting.