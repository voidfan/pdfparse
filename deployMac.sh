#!/usr/bin/env bash
# MinerU2.5 document parsing service -- macOS native deploy script (Apple Silicon / Metal GPU)
#
# Does not use Docker (containers cannot access Metal); builds and runs directly on this Mac:
#   * llama.cpp shared library uses the yzma prebuilt Metal version (arm64);
#   * Go binary is built with -tags llamacpp as a native arm64 process;
#   * Child process is supervised by supervisor, auto-restarts after crash/OOM; stop also stops supervisor;
#   * model.ngl=99, all layers of the main model + mtmd vision encoder offloaded to GPU;
#   * CPU thread count defaults to the number of performance cores to avoid competing with Metal scheduling.
#
# Usage:
#   ./deployMac.sh              # build (on demand) + start in background (same as up)
#   ./deployMac.sh up           # same as above
#   ./deployMac.sh fg           # run in foreground (Ctrl-C to stop, convenient for viewing logs)
#   ./deployMac.sh down         # stop the service (graceful exit via SIGTERM)
#   ./deployMac.sh restart      # down + up
#   ./deployMac.sh logs         # follow logs
#   ./deployMac.sh status       # show process / health status
#   ./deployMac.sh build        # install Metal shared libraries + build binaries (does not start)
#   ./deployMac.sh doctor       # doctor check: Metal / architecture / libraries / model / port
#   ./deployMac.sh clean        # stop and remove build artifacts and runtime state
#
# Environment variable overrides:
#   HOST_PORT=8188              HTTP port
#   MODEL_ROOT=<repo>/model     model root directory (auto-locates snapshot dir in HF cache layout)
#   MODEL_DIR=<dir>             directory containing gguf directly (skips auto lookup)
#   MAIN_GGUF / MMPROJ_GGUF     model filenames (defaults below)
#   LIBDIR=<repo>/server/lib    llama.cpp shared library directory
#   LLAMA_VERSION=v1.1.1        llama.cpp version (logs only; install uses LLAMA_UPSTREAM build number)
#   LLAMA_UPSTREAM=b12977       prebuilt build number for v1.1.1; library mismatch triggers reinstall
#   MU_MODEL_NGL=99             GPU offload layers (0 = CPU only)
#   MU_MODEL_THREADS=<perf cores> CPU thread count
#   MU_MODEL_CTX_SIZE=16384     context length (split evenly by n_batch_slots)
#   MU_MODEL_N_BATCH_SLOTS=4    multi-sequence batching slots
#   MU_MODEL_FLASH_ATTN=auto    flash attention: auto|on|off
#   CONFIG=<path>               YAML config passed to the service (MU_CONFIG)
#   EXTRA_ARGS="..."            extra args appended to mineru-api (split on spaces)
#   READY_TIMEOUT=300           seconds to wait for /health readiness
#   GO_BIN=/path/to/go          specify Go toolchain (default auto-finds >= the version required by go.mod)
#
# Other MU_* environment variables are passed through to the service as-is (e.g. MU_LOG_LEVEL=debug).
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SERVER_DIR="$REPO_DIR/server"
BIN_DIR="$SERVER_DIR/bin"
BIN="$BIN_DIR/mineru-api"
PARSE_CLI="$BIN_DIR/parse-cli"
LIBDIR="${LIBDIR:-$SERVER_DIR/lib}"
STATE_DIR="$REPO_DIR/.deploy-mac"
PID_FILE="$STATE_DIR/mineru-api.pid"
LOG_FILE="$STATE_DIR/mineru-api.log"

PORT="${HOST_PORT:-8188}"
MODEL_ROOT="${MODEL_ROOT:-$REPO_DIR/model}"
MODEL_DIR="${MODEL_DIR:-}"
MAIN_GGUF="${MAIN_GGUF:-MinerU2.5-Pro-2605-1.2B.Q8_0.gguf}"
MMPROJ_GGUF="${MMPROJ_GGUF:-MinerU2.5-Pro-2605-1.2B.mmproj-Q8_0.gguf}"
READY_TIMEOUT="${READY_TIMEOUT:-300}"
# llama.cpp version and go.mod's yzma binding must come from the same source: the binding matches the C
# struct layout field by field, so swapping the library without the binding (or vice versa) makes
# llama_init_from_model receive misaligned arguments.
# Install uses build number b12977 directly (not v1.1.1): yzma resolving semantic versions needs to fetch
# nightly-tag.txt from github.com, and this path often hits TLS timeouts on this machine.
LLAMA_VERSION="${LLAMA_VERSION:-v1.1.1}"
LLAMA_UPSTREAM="${LLAMA_UPSTREAM:-b12977}"
# The yzma binding in go.mod must match the library version pinned here; upgrading only one side misaligns the struct layout.
YZMA_PIN="${YZMA_PIN:-v1.35.0}"

info()  { echo "==> $*"; }
warn()  { echo "WARNING: $*" >&2; }
die()   { echo "ERROR: $*" >&2; exit 1; }

# ---------------------------------------------------------------- platform / toolchain

require_darwin() {
  [ "$(uname -s)" = "Darwin" ] || die "deployMac.sh only supports macOS; on Linux use deploy.sh"
}

detect_target() {
  # Note: the terminal may run under Rosetta (uname -m still reports x86_64);
  # use hw.optional.arm64 to detect the real hardware so Apple Silicon gets Metal.
  if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = "1" ]; then
    TARGET_ARCH="arm64"
    # yzma only provides prebuilt Metal libraries for macOS arm64
    PROCESSOR="metal"
    [ "$(uname -m)" = "arm64" ] || \
      warn "Detected Apple Silicon (current shell is under Rosetta); will build a native arm64 process"
  elif [ "$(uname -m)" = "x86_64" ]; then
    TARGET_ARCH="amd64"
    PROCESSOR="cpu"
    warn "Intel Mac has no prebuilt Metal library; falling back to CPU"
  else
    die "Unsupported CPU architecture: $(uname -m)"
  fi
  GPU_LABEL="CPU"
  [ "$PROCESSOR" = "metal" ] && GPU_LABEL="Metal"
  # All go build / go run cross-compile to the target architecture: this keeps the service a native arm64 process
  # and makes the yzma CLI use runtime.GOARCH=arm64 to select the Metal prebuilt package.
  GO_TARGET_ENV="GOOS=darwin GOARCH=$TARGET_ARCH CGO_ENABLED=0"
}

# Version declared in go.mod / yzma version, to avoid defining them in both the script and the module
go_mod_value() {
  awk -v key="$1" '$1 == key { print $2; exit }' "$SERVER_DIR/go.mod"
}
yzma_version() {
  awk '$1 == "github.com/hybridgroup/yzma" && $2 ~ /^v/ { print $2; exit }' "$SERVER_DIR/go.mod"
}

# Binding and library must come from the same source: upgrading only go.mod's yzma without changing
# LLAMA_UPSTREAM makes the new binding read the old library's struct layout (no error, just misaligned
# argument values). Change both together when upgrading.
check_pins() {
  local v
  v="$(yzma_version)"
  [ -n "$v" ] || die "Cannot find github.com/hybridgroup/yzma dependency in go.mod"
  [ "$v" = "$YZMA_PIN" ] || \
    die "go.mod's yzma is $v, but the script pins llama.cpp $LLAMA_VERSION ($LLAMA_UPSTREAM) on $YZMA_PIN. Update YZMA_PIN / LLAMA_UPSTREAM together when upgrading the binding."
}

version_ge() { # $1 >= $2 ?
  awk -v a="$1" -v b="$2" 'BEGIN {
    na = split(a, x, "."); nb = split(b, y, ".")
    for (i = 1; i <= 3; i++) {
      xv = (i <= na ? x[i] + 0 : 0); yv = (i <= nb ? y[i] + 0 : 0)
      if (xv > yv) exit 0
      if (xv < yv) exit 1
    }
    exit 0
  }'
}

go_bin_version() { # $1 = go executable
  "$1" version 2>/dev/null | sed -nE 's/^go version go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p'
}

# Select a Go that can build this project: prefer system go (>= go.mod requirement), otherwise use the
# go1.26 toolchain already downloaded in the module cache. On macOS, a Homebrew/official Go that is x86_64
# (Rosetta) can still cross-compile a pure Go program with GOARCH=arm64 just fine.
find_go() {
  [ -n "${GO_BIN:-}" ] && { [ -x "$GO_BIN" ] || die "GO_BIN=$GO_BIN is not executable"; return 0; }
  local req host_os host_arch modcache cand best best_ver ver
  req="$(go_mod_value go)"; req="${req:-1.26.0}"
  host_os="$(uname -s | tr '[:upper:]' '[:lower:]')"

  if command -v go >/dev/null 2>&1; then
    cand="$(command -v go)"
    host_arch="$(GOTOOLCHAIN=local "$cand" env GOHOSTARCH 2>/dev/null || echo amd64)"
    ver="$(GOTOOLCHAIN=local go_bin_version "$cand")"
    if [ -n "$ver" ] && version_ge "$ver" "$req"; then
      GO_BIN="$cand"
      return 0
    fi
  else
    host_arch="$(uname -m)"; [ "$host_arch" = "x86_64" ] && host_arch="amd64"
    cand=""
  fi

  # Fallback: toolchain already downloaded in the module cache (cached when GOTOOLCHAIN=auto switches)
  modcache="$(GOTOOLCHAIN=local "${cand:-go}" env GOMODCACHE 2>/dev/null || true)"
  [ -n "$modcache" ] || modcache="$HOME/go/pkg/mod"
  best=""; best_ver=""
  for ver_bin in "$modcache"/golang.org/toolchain@v0.0.1-go*."$host_os"-"$host_arch"/bin/go; do
    [ -x "$ver_bin" ] || continue
    ver="$(go_bin_version "$ver_bin")"
    [ -n "$ver" ] || continue
    version_ge "$ver" "$req" || continue
    if [ -z "$best" ] || version_ge "$ver" "$best_ver"; then
      best="$ver_bin"; best_ver="$ver"
    fi
  done
  if [ -n "$best" ]; then
    GO_BIN="$best"
    info "Using cached Go $best_ver: $GO_BIN" >&2
    return 0
  fi
  die "Cannot find Go >= $req. Install Go $req+, or specify GO_BIN=/path/to/go"
}

# Module proxy: automatically switch to a domestic mirror / direct when the default proxy is unreachable.
# The commonly configured GOPROXY=https://proxy.golang.org,direct does not work at all on some networks,
# so probe candidates with a HEAD request instead of trusting them blindly.
GO_PROXY_ARGS=""
probe_goproxy() {
  case "$1" in
    http://*|https://*) ;;
    *) return 1 ;;
  esac
  curl -4 -fsS --max-time 4 -o /dev/null "${1%/}/github.com/hybridgroup/yzma/@v/list" 2>/dev/null
}

pick_goproxy() {
  [ -n "$GO_PROXY_ARGS" ] && return 0
  local entry
  while IFS= read -r entry; do
    entry="$(printf '%s' "$entry" | tr -d '[:space:]')"
    [ -n "$entry" ] || continue
    if probe_goproxy "$entry"; then
      info "Using Go module proxy: $entry" >&2
      GO_PROXY_ARGS="GOPROXY=$entry,direct"
      return 0
    fi
  done <<EOF
$(printf '%s' "${GOPROXY:-}" | tr ',' '\n')
https://goproxy.cn
EOF
  warn "Go module proxy unreachable; falling back to GOPROXY=direct (may be slow)"
  GO_PROXY_ARGS="GOPROXY=direct GOSUMDB=off"
}

run_go_net() { # go commands that need module network access
  pick_goproxy
  # shellcheck disable=SC2086  # GO_TARGET_ENV / GO_PROXY_ARGS are space-separated simple KEY=VALUE lists
  if ( cd "$SERVER_DIR" && env GOTOOLCHAIN=local $GO_TARGET_ENV $GO_PROXY_ARGS "$GO_BIN" "$@" ); then
    return 0
  fi
  if [ "$GO_PROXY_ARGS" != "GOPROXY=direct GOSUMDB=off" ]; then
    warn "Download from $GO_PROXY_ARGS failed; retrying with GOPROXY=direct ..."
    GO_PROXY_ARGS="GOPROXY=direct GOSUMDB=off"
    ( cd "$SERVER_DIR" && env GOTOOLCHAIN=local $GO_TARGET_ENV $GO_PROXY_ARGS "$GO_BIN" "$@" )
  else
    return 1
  fi
}

# ---------------------------------------------------------------- model

# Locate the model; sets MODEL_PATH / MMPROJ_PATH on success, returns 1 on failure (does not exit)
find_model() {
  local dir="$MODEL_DIR" hit
  if [ -z "$dir" ]; then
    if [ -f "$MODEL_ROOT/$MAIN_GGUF" ] && [ -f "$MODEL_ROOT/$MMPROJ_GGUF" ]; then
      dir="$MODEL_ROOT"
    else
      hit="$(find "$MODEL_ROOT" -maxdepth 8 -name "$MAIN_GGUF" -print -quit 2>/dev/null || true)"
      [ -n "$hit" ] || return 1
      dir="$(cd "$(dirname "$hit")" && pwd)"
    fi
  fi
  [ -f "$dir/$MAIN_GGUF" ] && [ -f "$dir/$MMPROJ_GGUF" ] || return 1
  MODEL_DIR="$dir"
  MODEL_PATH="$dir/$MAIN_GGUF"
  MMPROJ_PATH="$dir/$MMPROJ_GGUF"
}

resolve_model() {
  find_model && return 0
  die "Cannot find $MAIN_GGUF / $MMPROJ_GGUF under ${MODEL_DIR:-$MODEL_ROOT}; specify with MODEL_DIR=<dir>"
}

# ---------------------------------------------------------------- build

libs_ok() {
  local f="$LIBDIR/libllama.dylib" archs want
  [ -f "$f" ] || return 1
  [ -f "$LIBDIR/libmtmd.dylib" ] || return 1
  [ -f "$LIBDIR/libggml.dylib" ] || return 1
  if [ "$PROCESSOR" = "metal" ] && [ ! -f "$LIBDIR/libggml-metal.dylib" ]; then
    return 1
  fi
  # Prevent reusing old Rosetta/Intel libraries. lipo reports Intel as x86_64, while Go's GOARCH calls it amd64
  if command -v lipo >/dev/null 2>&1; then
    want="$TARGET_ARCH"
    [ "$want" = "amd64" ] && want="x86_64"
    archs="$(lipo -archs "$f" 2>/dev/null || true)"
    case " $archs " in
      *" $want "*) ;;
      *) return 1 ;;
    esac
  fi
  # The library must come from the same source as go.mod's yzma binding: the 1.1.1 ABI only accepts b12977.
  # Installing by build number records only tag (no upstream_tag); accept both.
  grep -qE "\"(upstream_tag|tag)\": \"$LLAMA_UPSTREAM\"" "$LIBDIR/yzma-install.json" 2>/dev/null || return 1
  return 0
}

install_libs() {
  find_go
  check_pins
  local ver
  ver="$(yzma_version)"; ver="${ver:-v1.35.0}"
  mkdir -p "$LIBDIR"
  info "Downloading llama.cpp prebuilt shared libraries ($PROCESSOR, darwin/$TARGET_ARCH, yzma $ver, llama.cpp $LLAMA_VERSION / $LLAMA_UPSTREAM) -> $LIBDIR"
  local -a args=(
    run "github.com/hybridgroup/yzma@${ver}" install
    --lib "$LIBDIR" --processor "$PROCESSOR" --os darwin --version "$LLAMA_UPSTREAM"
  )
  # If the directory already has an old version (e.g. an accidentally installed x86_64 CPU library), yzma skips installation by default
  if [ -n "$(ls -A "$LIBDIR" 2>/dev/null || true)" ]; then
    args+=(--upgrade)
  fi
  run_go_net "${args[@]}"
}

ensure_libs() {
  if libs_ok; then
    return 0
  fi
  if [ -d "$LIBDIR" ] && [ -n "$(ls -A "$LIBDIR" 2>/dev/null)" ]; then
    warn "Libraries in $LIBDIR are missing, architecturally incompatible, or not version $LLAMA_UPSTREAM; re-downloading"
  fi
  install_libs
  libs_ok || die "Shared library verification failed after install: $LIBDIR"
}

build_binaries() {
  find_go
  check_pins
  info "Building Go binaries (GOOS=darwin GOARCH=$TARGET_ARCH, -tags llamacpp)"
  mkdir -p "$BIN_DIR"
  # shellcheck disable=SC2016
  run_go_net build -tags llamacpp -trimpath \
    -o "$BIN" ./cmd/mineru-api
  run_go_net build -tags llamacpp -trimpath \
    -o "$PARSE_CLI" ./cmd/parse-cli
  [ -x "$BIN" ] || die "Build failed: $BIN does not exist"
}

ensure_binary() {
  local newer want
  if [ -x "$BIN" ] && [ -x "$PARSE_CLI" ]; then
    # Rebuild if the architecture mismatches (e.g. previously built as Rosetta x86_64) or sources are newer
    if command -v lipo >/dev/null 2>&1; then
      want="$TARGET_ARCH"
      [ "$want" = "amd64" ] && want="x86_64"
      case " $(lipo -archs "$BIN" 2>/dev/null) " in
        *" $want "*) ;;
        *) build_binaries; return 0 ;;
      esac
    fi
    newer="$(find "$SERVER_DIR" \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' \) \
      -newer "$BIN" -print -quit 2>/dev/null || true)"
    [ -z "$newer" ] && return 0
    info "Source changes detected; rebuilding" >&2
  fi
  build_binaries
}

# ---------------------------------------------------------------- process management

running_pid() {
  local pid cmd
  [ -f "$PID_FILE" ] || return 1
  pid="$(cat "$PID_FILE" 2>/dev/null || true)"
  [ -n "$pid" ] || return 1
  kill -0 "$pid" 2>/dev/null || return 1
  cmd="$(ps -p "$pid" -o command= 2>/dev/null || true)"
  case "$cmd" in
    *"$BIN"*) printf '%s\n' "$pid" ;;
    *) return 1 ;; # PID reused by the system
  esac
}

port_in_use() {
  lsof -nP -iTCP:"$PORT" -sTCP:LISTEN >/dev/null 2>&1
}

health_code() {
  curl -s -o /dev/null -w '%{http_code}' --max-time 3 \
    "http://127.0.0.1:$PORT/health" 2>/dev/null || true
}

wait_ready() {
  local pid="$1" i
  for ((i = 1; i <= READY_TIMEOUT; i++)); do
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "Service process has exited; recent log:" >&2
      tail -n 80 "$LOG_FILE" >&2 || true
      return 1
    fi
    if curl -fsS -o /dev/null --max-time 2 "http://127.0.0.1:$PORT/health" 2>/dev/null; then
      return 0
    fi
    if [ $((i % 15)) -eq 0 ]; then
      info "Waiting for model to finish loading... ${i}s"
    fi
    sleep 1
  done
  echo "Service was not ready within ${READY_TIMEOUT}s; recent log:" >&2
  tail -n 80 "$LOG_FILE" >&2 || true
  return 1
}

service_env() { # output environment variables needed to run the service (one KEY=VALUE per line)
  local threads ngl
  threads="${MU_MODEL_THREADS:-$(sysctl -n hw.perflevel0.logicalcpu 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 4)}"
  if [ -n "${MU_MODEL_NGL:-}" ]; then
    ngl="$MU_MODEL_NGL"
  elif [ "$PROCESSOR" = "metal" ]; then
    ngl=99
  else
    ngl=0
  fi

  printf '%s\n' \
    "MU_MODEL_BACKEND=yzma" \
    "MU_MODEL_LIB_DIR=$LIBDIR" \
    "YZMA_LIB=$LIBDIR" \
    "MU_MODEL_PATH=$MODEL_PATH" \
    "MU_MODEL_MMPROJ=$MMPROJ_PATH" \
    "MU_MODEL_NGL=$ngl" \
    "MU_MODEL_THREADS=$threads" \
    "MU_SERVER_PORT=$PORT"
  [ -n "${CONFIG:-}" ] && printf '%s\n' "MU_CONFIG=$CONFIG"
}

prepare() {
  require_darwin
  detect_target
  command -v curl >/dev/null 2>&1 || die "curl not found"
  ensure_libs
  ensure_binary
  resolve_model
}

start() {
  prepare

  if pid="$(running_pid)"; then
    info "Service is already running (PID $pid): http://127.0.0.1:$PORT"
    return 0
  fi
  if port_in_use; then
    die "Port $PORT is already in use (try HOST_PORT=8081)"
  fi

  mkdir -p "$STATE_DIR"
  {
    echo
    echo "===== $(date '+%Y-%m-%d %H:%M:%S') start (${GPU_LABEL}, arch=${TARGET_ARCH}) ====="
  } >>"$LOG_FILE"

  # bash 3.2 compatibility: read the env lines into an array first
  local -a envs=()
  local line
  while IFS= read -r line; do envs+=("$line"); done < <(service_env)
  local -a extra=()
  # shellcheck disable=SC2206  # EXTRA_ARGS needs to be split on spaces
  [ -n "${EXTRA_ARGS:-}" ] && extra=(${EXTRA_ARGS})

  local -a cmd=(env "${envs[@]}" "$BIN")
  if [ "${#extra[@]}" -gt 0 ]; then cmd+=("${extra[@]}"); fi

  info "Model: $MODEL_PATH"
  info "mmproj: $MMPROJ_PATH"
  info "GPU: $GPU_LABEL (ngl=$(printf '%s\n' "${envs[@]}" | sed -n 's/^MU_MODEL_NGL=//p'))"
  info "Log: $LOG_FILE"

  # Supervisor: auto-restarts the child after a crash/OOM, preserving env and signal forwarding.
  # stop sends TERM to the supervisor; cleanup sends TERM first, then KILLs the child as a fallback.
  nohup bash -c '
    log="$1"; shift
    child=""
    cleanup() {
      trap - TERM INT
      if [ -n "$child" ]; then
        kill -TERM "$child" 2>/dev/null || true
        i=0
        while kill -0 "$child" 2>/dev/null && [ "$i" -lt 45 ]; do
          sleep 1
          i=$((i + 1))
        done
        kill -KILL "$child" 2>/dev/null || true
        wait "$child" 2>/dev/null || true
      fi
      exit 0
    }
    trap cleanup TERM INT
    delay=2
    while :; do
      started=$(date +%s)
      "$@" >>"$log" 2>&1 &
      child=$!
      wait "$child"
      status=$?
      ran=$(( $(date +%s) - started ))
      [ "$ran" -ge 60 ] && delay=2
      echo "[supervisor] mineru-api exited status=$status after ${ran}s; restarting in ${delay}s" >>"$log"
      sleep "$delay"
      [ "$delay" -lt 30 ] && delay=$((delay * 2))
    done
  ' supervisor "$LOG_FILE" "${cmd[@]}" >>"$LOG_FILE" 2>&1 &
  local pid=$!
  echo "$pid" >"$PID_FILE"

  info "Waiting for service readiness (http://127.0.0.1:$PORT/health) ..."
  if wait_ready "$pid"; then
    info "Service started: http://127.0.0.1:$PORT"
    echo "   Health check: curl -i http://127.0.0.1:$PORT/health   # expect 200"
    echo "   View logs: ./deployMac.sh logs"
  else
    stop
    exit 1
  fi
}

run_fg() {
  prepare
  local -a envs=()
  local line
  while IFS= read -r line; do envs+=("$line"); done < <(service_env)
  local -a extra=()
  # shellcheck disable=SC2206
  [ -n "${EXTRA_ARGS:-}" ] && extra=(${EXTRA_ARGS})
  info "Running in foreground (Ctrl-C to stop): http://127.0.0.1:$PORT   GPU: $GPU_LABEL"
  exec env "${envs[@]}" "$BIN" ${extra[@]+"${extra[@]}"}
}

stop() {
  local pid i
  if ! pid="$(running_pid)"; then
    rm -f "$PID_FILE"
    info "Service is not running"
    return 0
  fi
  info "Stopping service (PID $pid) ..."
  kill -TERM "$pid" 2>/dev/null || true
  for ((i = 1; i <= 60; i++)); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 1
  done
  if kill -0 "$pid" 2>/dev/null; then
    warn "Graceful shutdown timed out; forcing termination"
    kill -KILL "$pid" 2>/dev/null || true
  fi
  rm -f "$PID_FILE"
  info "Stopped"
}

status() {
  local pid code
  if pid="$(running_pid)"; then
    echo "Process: running (PID $pid)"
  else
    echo "Process: not running"
  fi
  echo "Address:  http://127.0.0.1:$PORT"
  echo "Log:      $LOG_FILE"
  echo "Build:    $BIN"
  echo "Shared lib: $LIBDIR"
  if command -v curl >/dev/null 2>&1; then
    code="$(health_code)"
    echo "/health:  ${code:-no response}"
  fi
}

logs() {
  [ -f "$LOG_FILE" ] || die "Log file does not exist: $LOG_FILE"
  tail -n 200 -f "$LOG_FILE"
}

doctor() {
  require_darwin
  detect_target
  echo "== System"
  echo "   macOS:  $(sw_vers -productVersion 2>/dev/null || echo '?') ($(uname -m))"
  echo "   CPU:    $(sysctl -n machdep.cpu.brand_string 2>/dev/null || echo '?')"
  echo "   Performance cores: $(sysctl -n hw.perflevel0.logicalcpu 2>/dev/null || echo '?')  Total cores: $(sysctl -n hw.ncpu 2>/dev/null || echo '?')"
  echo "   Memory: $(( $(sysctl -n hw.memsize 2>/dev/null || echo 0) / 1024 / 1024 / 1024 )) GB"

  echo "== GPU"
  if [ "$PROCESSOR" = "metal" ]; then
    system_profiler SPDisplaysDataType 2>/dev/null \
      | sed -n -E 's/^[[:space:]]+(Chipset Model|Total Number of Cores|Metal[^:]*):[[:space:]]*(.*)$/   \1: \2/p' \
      | head -6 || true
    echo "   Target: Metal, native arm64, ngl=${MU_MODEL_NGL:-99}"
  else
    echo "   Target: CPU (Intel Mac has no prebuilt Metal library)"
  fi

  echo "== Toolchain"
  find_go
  echo "   Go:     $(GOTOOLCHAIN=local go_bin_version "$GO_BIN") ($GO_BIN)"
  echo "   Required: $(go_mod_value go)"

  echo "== Shared libraries ($LIBDIR)"
  if [ -d "$LIBDIR" ]; then
    local f archs installed
    installed="$(sed -n 's/.*"upstream_tag": *"\(b[0-9]*\)".*/\1/p' "$LIBDIR/yzma-install.json" 2>/dev/null)"
    [ -n "$installed" ] || installed="$(sed -n 's/.*"tag": *"\(b[0-9]*\)".*/\1/p' "$LIBDIR/yzma-install.json" 2>/dev/null)"
    for f in "$LIBDIR"/libllama.dylib "$LIBDIR"/libggml.dylib "$LIBDIR"/libggml-metal.dylib "$LIBDIR"/libmtmd.dylib; do
      [ -f "$f" ] || { echo "   Missing: $(basename "$f")"; continue; }
      archs="$(lipo -archs "$f" 2>/dev/null || echo '?')"
      echo "   $(basename "$f")  [$archs]"
    done
    echo "   Expected: llama.cpp $LLAMA_VERSION ($LLAMA_UPSTREAM)"
    echo "   Installed: ${installed:-?}"
    libs_ok && echo "   Status: OK" || echo "   Status: needs re-download (./deployMac.sh build)"
  else
    echo "   Directory does not exist (./deployMac.sh build will download)"
  fi

  echo "== Binaries"
  if [ -x "$BIN" ]; then
    echo "   $BIN [$(lipo -archs "$BIN" 2>/dev/null || echo '?')]"
  else
    echo "   Not built"
  fi

  echo "== Model"
  if find_model 2>/dev/null; then
    echo "   $MODEL_PATH"
    echo "   $MMPROJ_PATH"
    du -h "$MODEL_PATH" "$MMPROJ_PATH" 2>/dev/null | sed 's/^/   /' || true
  else
    echo "   Not found (MODEL_ROOT=$MODEL_ROOT)"
  fi

  echo "== Service"
  status
}

clean() {
  stop
  rm -rf "$BIN_DIR" "$LIBDIR" "$STATE_DIR"
  info "Removed $BIN_DIR, $LIBDIR, $STATE_DIR"
}

case "${1:-up}" in
  up|start)   start ;;
  fg|run)     run_fg ;;
  down|stop)  stop ;;
  restart)    stop; start ;;
  logs)       logs ;;
  status|ps)  status ;;
  build)      require_darwin; detect_target; ensure_libs; build_binaries; info "Build complete" ;;
  doctor)     doctor ;;
  clean)      clean ;;
  -h|--help|help)
    awk 'NR > 1 { if ($0 !~ /^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
    ;;
  *) die "Unknown command: $1 (available: up|fg|down|restart|logs|status|build|doctor|clean)" ;;
esac
