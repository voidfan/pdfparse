#!/usr/bin/env bash
# smoke-test.sh — 对运行中的 mineru-api 做端到端冒烟测试（MinerU V1 API）。
# 用法: BASE_URL=http://localhost:8080 ./scripts/smoke-test.sh
#
# 覆盖: health/models/tiers/usage、同步 file_parse、异步 tasks 轮询与结果、
#       uploads 生命周期、错误语义、取消、并发排队、批量 ZIP。
# 依赖: curl
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TESTDATA="$SCRIPT_DIR/../testdata"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT
BODY="$TMPDIR/body"

pass() { echo "  ✓ $1"; }
fail() { echo "  ✗ $1" >&2; echo "--- 响应 ---" >&2; cat "$BODY" >&2 2>/dev/null || true; echo >&2; exit 1; }

command -v curl >/dev/null 2>&1 || { echo "需要 curl" >&2; exit 2; }

# http <curl args...>：响应体写入 $BODY，状态码写入 $CODE
http() {
  CODE="$(curl -sS -o "$BODY" -w '%{http_code}' "$@" || true)"
}

# 从 $BODY 取字段（JSON 为单行，第一个匹配即顶层/首个元素）
jstr() { grep -o "\"$1\":\"[^\"]*\"" "$BODY" | head -1 | cut -d'"' -f4; }
jnum() {
  grep -o '"progress":{[^}]*}' "$BODY" | head -1 \
    | grep -o "\"$1\":[0-9]*" | cut -d: -f2
}
jcode() { grep -o '"code":"[^"]*"' "$BODY" | head -1 | cut -d'"' -f4; }

[ -f "$TESTDATA/sample.pdf" ] || (cd "$SCRIPT_DIR/.." && go run ./tools/gen-testdata testdata)

echo "== 0. 等待服务就绪 (GET /health)"
ready=0
for _ in $(seq 1 90); do
  http "$BASE_URL/health"
  if [ "$CODE" = "200" ] && [ "$(jstr status)" = "ok" ]; then ready=1; break; fi
  sleep 1
done
[ "$ready" = "1" ] || fail "服务未就绪 ($BASE_URL/health -> ${CODE:-无响应})"
pass "health status=ok"

echo "== 1. 元数据接口"
http "$BASE_URL/health"
[ "$CODE" = "200" ] && pass "GET /health -> 200" || fail "health got $CODE"
[ "$(jstr version)" = "4.0.0" ] && pass "version=4.0.0" || fail "unexpected version: $(jstr version)"
grep -q '"output_formats":\[[^]]*"zip"' "$BODY" && pass "features.output_formats 含 zip" || fail "missing zip format"

http "$BASE_URL/models"
MODEL_ID="$(jstr id)"
[ "$CODE" = "200" ] && [ -n "$MODEL_ID" ] && pass "GET /models -> $MODEL_ID" || fail "models got $CODE"
http "$BASE_URL/models/$MODEL_ID"
[ "$CODE" = "200" ] && pass "GET /models/$MODEL_ID -> 200" || fail "model got $CODE"

http "$BASE_URL/tiers"
[ "$CODE" = "200" ] && [ "$(jstr id)" = "standard" ] && pass "GET /tiers -> standard" || fail "tiers got $CODE"

http "$BASE_URL/usage"
[ "$CODE" = "200" ] && [ "$(jstr object)" = "usage" ] && pass "GET /usage -> usage" || fail "usage got $CODE"

echo "== 2. 同步解析 (POST /v1/file_parse — V1 信封)"
http -F "files=@$TESTDATA/sample.pdf" \
  "$BASE_URL/v1/file_parse?output_formats=markdown&page_range=1&wait_timeout=120"
[ "$CODE" = "200" ] && pass "file_parse -> 200" || fail "file_parse got $CODE: $(jcode)"
[ "$(jstr status)" = "completed" ] && pass "status=completed" || fail "status=$(jstr status)"
grep -q '"status":"completed"' "$BODY" && pass "file status=completed" || fail "file status missing"
grep -q '"markdown":"[^"]' "$BODY" && pass "content.markdown 非空" || fail "missing content.markdown"

echo "== 2b. 旧版同步接口 (POST /file_parse，MinerU 3.x 参数/信封)"
http -F "return_md=true" -F "files=@$TESTDATA/sample.pdf" "$BASE_URL/file_parse"
[ "$CODE" = "200" ] && pass "legacy file_parse -> 200" || fail "legacy file_parse got $CODE: $(jcode)"
[ "$(jstr status)" = "completed" ] && pass "legacy status=completed" || fail "legacy status=$(jstr status)"
grep -q '"results":{"' "$BODY" && pass "legacy results 信封" || fail "missing legacy results"
grep -q '"md_content":"[^"]' "$BODY" && pass "legacy md_content 非空" || fail "missing legacy md_content"
grep -q '"status_url":"[^"]*/tasks/' "$BODY" && pass "legacy status_url 无 /v1" || fail "legacy status_url=$(jstr status_url)"

# return_images=true 必须被接受（3.x 语义：返回 results.<stem>.images）
http -F "return_md=true" -F "return_images=true" -F "files=@$TESTDATA/sample.png" "$BASE_URL/file_parse"
[ "$CODE" = "200" ] && pass "legacy return_images=true -> 200" || fail "legacy return_images got $CODE: $(jcode)"

echo "== 3. 异步解析 PDF + 轮询 + 结果"
http -F "files=@$TESTDATA/sample.pdf" \
  "$BASE_URL/tasks?output_formats=markdown&output_formats=middle_json"
[ "$CODE" = "202" ] && pass "POST /tasks -> 202" || fail "create task got $CODE"
TASK_ID="$(jstr task_id)"
[ -n "$TASK_ID" ] && pass "task_id=$TASK_ID" || fail "no task_id"
[ "$(jstr status_url)" = "/tasks/$TASK_ID" ] && pass "status_url 正确（无 /v1）" || fail "status_url=$(jstr status_url)"

st=""
for i in $(seq 1 180); do
  http "$BASE_URL/tasks/$TASK_ID"
  st="$(jstr status)"
  case "$st" in
    completed|partial) pass "轮询 $i 次后 status=$st"; break ;;
    failed|canceled) fail "task $st: $(jstr message)" ;;
  esac
  sleep 2
done
[ "$st" = "completed" ] || fail "task did not finish in time (last=$st)"
[ "$(jnum total)" = "1" ] && pass "progress.total=1" || fail "progress.total=$(jnum total)"
PR="$(jstr page_range)"
[ -n "$PR" ] && pass "实际 page_range=$PR" || fail "missing page_range"

http "$BASE_URL/tasks/$TASK_ID/result"
[ "$CODE" = "200" ] && pass "GET result -> 200" || fail "result got $CODE"
grep -q '"markdown":"[^"]' "$BODY" && pass "结果内联 markdown" || fail "missing markdown in result"
grep -q '"middle_json":{' "$BODY" && pass "结果内联 middle_json" || fail "missing middle_json in result"

echo "== 4. uploads 生命周期"
printf '%%PDF-smoke' > "$TMPDIR/u.pdf"
SZ=$(wc -c < "$TMPDIR/u.pdf" | tr -d ' ')
http -X POST -H 'Content-Type: application/json' -d \
  "{\"filename\":\"u.pdf\",\"bytes\":$SZ,\"mime_type\":\"application/pdf\"}" \
  "$BASE_URL/uploads"
[ "$CODE" = "200" ] && pass "创建 upload -> 200" || fail "create upload got $CODE"
UPLOAD_ID="$(jstr id)"
[ "$(jstr status)" = "pending" ] && [ -n "$UPLOAD_ID" ] && pass "upload status=pending" || fail "bad upload: $(jstr status)"
http -X PUT -H 'Content-Type: application/pdf' --data-binary "@$TMPDIR/u.pdf" \
  "$BASE_URL/uploads/$UPLOAD_ID/content"
[ "$CODE" = "200" ] && pass "PUT content -> 200" || fail "put content got $CODE"
http -X POST -H 'Content-Type: application/json' -d '{}' "$BASE_URL/uploads/$UPLOAD_ID/complete"
[ "$CODE" = "200" ] && [ "$(jstr status)" = "completed" ] && pass "complete -> completed" || fail "complete got $CODE"
FILE_ID="$(grep -o '"file":{"id":"[^"]*"' "$BODY" | head -1 | cut -d'"' -f6)"
[ -n "$FILE_ID" ] && pass "upload 关联 file_id=$FILE_ID" || fail "no file id"
http "$BASE_URL/files/$FILE_ID"
[ "$CODE" = "200" ] && pass "GET /files/{id} -> 200" || fail "get file got $CODE"
http "$BASE_URL/files/$FILE_ID/content"
[ "$CODE" = "403" ] && pass "源文件内容下载 -> 403" || fail "source content got $CODE"

echo "== 5. 错误语义"
http "$BASE_URL/tasks/no-such-task"
[ "$CODE" = "404" ] && [ "$(jcode)" = "job_not_found" ] && pass "未知任务 -> 404 job_not_found" || fail "unknown task got $CODE $(jcode)"
http -X DELETE "$BASE_URL/tasks/$TASK_ID"
[ "$CODE" = "409" ] && [ "$(jcode)" = "job_already_terminal" ] && pass "取消已完成任务 -> 409" || fail "delete finished got $CODE $(jcode)"

http -X POST -H 'Content-Type: application/json' \
  -d '{"files":[{"source":{"type":"inline","name":"a.png","data":"aGk="}}],"output_formats":["html"]}' \
  "$BASE_URL/parse/jobs"
[ "$CODE" = "403" ] && [ "$(jcode)" = "feature_requires_api_key" ] && pass "html 格式 -> 403" || fail "html got $CODE $(jcode)"

http -X POST -H 'Content-Type: application/json' \
  -d '{"files":[{"source":{"type":"inline","name":"a.png","data":"aGk="}}],"output_formats":["nope"]}' \
  "$BASE_URL/parse/jobs"
[ "$CODE" = "400" ] && [ "$(jcode)" = "unsupported_output_format" ] && pass "未知格式 -> 400" || fail "unknown format got $CODE $(jcode)"

http -X POST -H 'Content-Type: application/json' -d '{}' "$BASE_URL/parse/jobs?tier=standard"
[ "$CODE" = "400" ] && pass "JSON 请求带查询参数 -> 400" || fail "query on JSON got $CODE"

http -X POST -H 'Content-Type: application/octet-stream' --data-binary 'x' "$BASE_URL/parse/jobs"
[ "$CODE" = "400" ] && [ "$(jcode)" = "invalid_request" ] && pass "raw 缺 filename -> 400" || fail "raw got $CODE $(jcode)"

http -X POST -H 'Content-Type: text/plain' --data-binary 'x' "$BASE_URL/parse/jobs"
[ "$CODE" = "415" ] && pass "不支持的 Content-Type -> 415" || fail "media type got $CODE"

echo "== 6. 取消进行中任务"
http -F "files=@$TESTDATA/sample.pdf" "$BASE_URL/tasks"
[ "$CODE" = "202" ] && pass "提交长任务 -> 202" || fail "create got $CODE"
CANCEL_ID="$(jstr task_id)"
sleep 0.3
http -X DELETE "$BASE_URL/tasks/$CANCEL_ID"
{ [ "$CODE" = "200" ] && [ "$(jstr status)" = "canceled" ]; } || [ "$CODE" = "409" ] \
  && pass "DELETE -> $CODE (200=已取消, 409=已完成)" || fail "cancel got $CODE $(jcode)"

echo "== 7. 并发排队（3 个 PDF 同时提交）"
ids=()
for _ in 1 2 3; do
  http -F "files=@$TESTDATA/sample.pdf" "$BASE_URL/tasks"
  [ "$CODE" = "202" ] || fail "concurrent create got $CODE"
  ids+=("$(jstr task_id)")
done
for id in "${ids[@]}"; do
  ok=0; st=""
  for _ in $(seq 1 180); do
    http "$BASE_URL/tasks/$id"
    st="$(jstr status)"
    case "$st" in
      completed) ok=1; break ;;
      failed|partial|canceled) break ;;
    esac
    sleep 2
  done
  [ "$ok" = "1" ] && pass "任务 $id completed" || fail "任务 $id 终态=$st"
done

echo "== 8. 批量 ZIP (/v1/file_parse response_format=zip)"
http -D "$TMPDIR/headers" -F "files=@$TESTDATA/sample.png" -F "files=@$TESTDATA/sample.png" \
  "$BASE_URL/v1/file_parse?response_format=zip&output_formats=zip&wait_timeout=120"
[ "$CODE" = "200" ] && pass "批量 zip -> 200" || fail "zip got $CODE $(jcode)"
grep -qi '^X-Mineru-Task-Id: ' "$TMPDIR/headers" && pass "ZIP 返回 X-MinerU-Task-Id" || fail "missing task id header"
cp "$BODY" "$TMPDIR/out.zip"
grep -aq 'manifest.json' "$TMPDIR/out.zip" || fail "zip 缺 manifest.json"
grep -aq '0001/' "$TMPDIR/out.zip" || fail "zip 缺 0001/"
grep -aq '0002/' "$TMPDIR/out.zip" || fail "zip 缺 0002/"
pass "zip 含 manifest.json + 0001/ + 0002/"

echo
echo "SMOKE TEST PASSED"
