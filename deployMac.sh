#!/usr/bin/env bash
# MinerU2.5 文档解析服务 —— macOS 原生部署脚本（Apple Silicon / Metal GPU）
#
# 不走 Docker（容器拿不到 Metal），直接在当前 Mac 上构建并运行：
#   * llama.cpp 共享库使用 yzma 预编译的 Metal 版（arm64）；
#   * Go 二进制用 -tags llamacpp 构建为 arm64 原生进程；
#   * 子进程由 supervisor 托管，崩溃/OOM 后自动重启；stop 会连同 supervisor 一起停止；
#   * model.ngl=99，主模型全部层 + mtmd 视觉编码器都 offload 到 GPU；
#   * CPU 线程数默认取性能核数量，避免和 Metal 抢调度。
#
# 用法:
#   ./deployMac.sh              # 构建（按需）+ 后台启动（等同 up）
#   ./deployMac.sh up           # 同上
#   ./deployMac.sh fg           # 前台运行（Ctrl-C 停止，方便看日志）
#   ./deployMac.sh down         # 停止服务（SIGTERM 优雅退出）
#   ./deployMac.sh restart      # down + up
#   ./deployMac.sh logs         # 跟踪日志
#   ./deployMac.sh status       # 查看进程 / 健康状态
#   ./deployMac.sh build        # 安装 Metal 共享库 + 构建二进制（不启动）
#   ./deployMac.sh doctor       # 环境自检：Metal / 架构 / 库 / 模型 / 端口
#   ./deployMac.sh clean        # 停止并删除构建产物与运行状态
#
# 可用环境变量覆盖:
#   HOST_PORT=8188              HTTP 端口
#   MODEL_ROOT=<repo>/model     模型根目录（自动在 HF 缓存布局里找快照目录）
#   MODEL_DIR=<dir>             直接包含 gguf 的目录（跳过自动查找）
#   MAIN_GGUF / MMPROJ_GGUF     模型文件名（默认见下）
#   LIBDIR=<repo>/server/lib    llama.cpp 共享库目录
#   MU_MODEL_NGL=99             GPU offload 层数（0 = 纯 CPU）
#   MU_MODEL_THREADS=<性能核数>  CPU 线程数
#   MU_MODEL_CTX_SIZE=16384     上下文长度（按 n_batch_slots 均分）
#   MU_MODEL_N_BATCH_SLOTS=4    多序列合批槽位
#   MU_MODEL_FLASH_ATTN=auto    flash attention: auto|on|off
#   CONFIG=<path>               传给服务的 YAML 配置（MU_CONFIG）
#   EXTRA_ARGS="..."            追加给 mineru-api 的参数（按空格拆分）
#   READY_TIMEOUT=300           等待 /health 就绪的秒数
#   GO_BIN=/path/to/go          指定 Go 工具链（默认自动找 >= go.mod 要求的版本）
#
# 其余 MU_* 环境变量原样透传给服务（如 MU_LOG_LEVEL=debug）。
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

info()  { echo "==> $*"; }
warn()  { echo "警告: $*" >&2; }
die()   { echo "错误: $*" >&2; exit 1; }

# ---------------------------------------------------------------- 平台 / 工具链

require_darwin() {
  [ "$(uname -s)" = "Darwin" ] || die "deployMac.sh 仅支持 macOS；Linux 请用 deploy.sh"
}

detect_target() {
  # 注意：终端可能运行在 Rosetta 下（uname -m 仍报 x86_64），
  # 用 hw.optional.arm64 判断真实硬件，保证 Apple Silicon 拿到 Metal。
  if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = "1" ]; then
    TARGET_ARCH="arm64"
    # yzma 只提供 macOS arm64 的 Metal 预编译库
    PROCESSOR="metal"
    [ "$(uname -m)" = "arm64" ] || \
      warn "检测到 Apple Silicon（当前 shell 在 Rosetta 下），将构建 arm64 原生进程"
  elif [ "$(uname -m)" = "x86_64" ]; then
    TARGET_ARCH="amd64"
    PROCESSOR="cpu"
    warn "Intel Mac 没有 Metal 预编译库，回退到 CPU 运行"
  else
    die "不支持的 CPU 架构: $(uname -m)"
  fi
  GPU_LABEL="CPU"
  [ "$PROCESSOR" = "metal" ] && GPU_LABEL="Metal"
  # 所有 go build / go run 都按目标架构交叉编译：既保证服务是 arm64 原生进程，
  # 也保证 yzma CLI 用 runtime.GOARCH=arm64 去选 Metal 预编译包。
  GO_TARGET_ENV="GOOS=darwin GOARCH=$TARGET_ARCH CGO_ENABLED=0"
}

# go.mod 里声明的版本 / yzma 版本，避免脚本和模块各写一份
go_mod_value() {
  awk -v key="$1" '$1 == key { print $2; exit }' "$SERVER_DIR/go.mod"
}
yzma_version() {
  awk '$1 == "github.com/hybridgroup/yzma" && $2 ~ /^v/ { print $2; exit }' "$SERVER_DIR/go.mod"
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

go_bin_version() { # $1 = go 可执行文件
  "$1" version 2>/dev/null | sed -nE 's/^go version go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p'
}

# 选择能编译本项目的 Go：优先系统 go（>= go.mod 要求），否则用 module cache
# 里已下载的 go1.26 toolchain。macOS 上 Homebrew/官方安装的 Go 如果是 x86_64
# （Rosetta），交叉编译 GOARCH=arm64 的纯 Go 程序完全没问题。
find_go() {
  [ -n "${GO_BIN:-}" ] && { [ -x "$GO_BIN" ] || die "GO_BIN=$GO_BIN 不可执行"; return 0; }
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

  # 回退：module cache 中已下载的 toolchain（GOTOOLCHAIN=auto 切换时缓存的）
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
    info "使用缓存的 Go $best_ver: $GO_BIN" >&2
    return 0
  fi
  die "找不到 >= $req 的 Go。请安装 Go $req+，或用 GO_BIN=/path/to/go 指定"
}

# 模块代理：默认代理不可达时自动切到国内镜像 / direct。
# 环境里常见的 GOPROXY=https://proxy.golang.org,direct 在部分网络下完全不通，
# 因此对候选项做一次 HEAD 探测，而不是盲目信任。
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
      info "使用 Go 模块代理: $entry" >&2
      GO_PROXY_ARGS="GOPROXY=$entry,direct"
      return 0
    fi
  done <<EOF
$(printf '%s' "${GOPROXY:-}" | tr ',' '\n')
https://goproxy.cn
EOF
  warn "Go 模块代理不可达，回退 GOPROXY=direct（可能较慢）"
  GO_PROXY_ARGS="GOPROXY=direct GOSUMDB=off"
}

run_go_net() { # 需要访问模块网络的 go 命令
  pick_goproxy
  # shellcheck disable=SC2086  # GO_TARGET_ENV / GO_PROXY_ARGS 是按空格的简单 KEY=VALUE 列表
  if ( cd "$SERVER_DIR" && env GOTOOLCHAIN=local $GO_TARGET_ENV $GO_PROXY_ARGS "$GO_BIN" "$@" ); then
    return 0
  fi
  if [ "$GO_PROXY_ARGS" != "GOPROXY=direct GOSUMDB=off" ]; then
    warn "从 $GO_PROXY_ARGS 下载失败，改用 GOPROXY=direct 重试 ..."
    GO_PROXY_ARGS="GOPROXY=direct GOSUMDB=off"
    ( cd "$SERVER_DIR" && env GOTOOLCHAIN=local $GO_TARGET_ENV $GO_PROXY_ARGS "$GO_BIN" "$@" )
  else
    return 1
  fi
}

# ---------------------------------------------------------------- 模型

# 查找模型；成功时设置 MODEL_PATH / MMPROJ_PATH，失败返回 1（不退出）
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
  die "在 ${MODEL_DIR:-$MODEL_ROOT} 下找不到 $MAIN_GGUF / $MMPROJ_GGUF，请用 MODEL_DIR=<目录> 指定"
}

# ---------------------------------------------------------------- 构建

libs_ok() {
  local f="$LIBDIR/libllama.dylib" archs
  [ -f "$f" ] || return 1
  [ -f "$LIBDIR/libmtmd.dylib" ] || return 1
  [ -f "$LIBDIR/libggml.dylib" ] || return 1
  if [ "$PROCESSOR" = "metal" ] && [ ! -f "$LIBDIR/libggml-metal.dylib" ]; then
    return 1
  fi
  # 防止复用 Rosetta/Intel 的旧库
  if command -v lipo >/dev/null 2>&1; then
    archs="$(lipo -archs "$f" 2>/dev/null || true)"
    case " $archs " in
      *" $TARGET_ARCH "*) ;;
      *) return 1 ;;
    esac
  fi
  return 0
}

install_libs() {
  find_go
  local ver
  ver="$(yzma_version)"; ver="${ver:-v1.30.0}"
  mkdir -p "$LIBDIR"
  info "下载 llama.cpp 预编译共享库 ($PROCESSOR, darwin/$TARGET_ARCH, yzma $ver) -> $LIBDIR"
  local -a args=(
    run "github.com/hybridgroup/yzma@${ver}" install
    --lib "$LIBDIR" --processor "$PROCESSOR" --os darwin
  )
  # 目录里已有旧版本（比如误装的 x86_64 CPU 库）时，yzma 默认会直接跳过安装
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
    warn "$LIBDIR 里的库缺失或架构不符（期望 $TARGET_ARCH），重新下载"
  fi
  install_libs
  libs_ok || die "共享库安装后校验失败: $LIBDIR"
}

build_binaries() {
  find_go
  info "构建 Go 二进制 (GOOS=darwin GOARCH=$TARGET_ARCH, -tags llamacpp)"
  mkdir -p "$BIN_DIR"
  # shellcheck disable=SC2016
  run_go_net build -tags llamacpp -trimpath \
    -o "$BIN" ./cmd/mineru-api
  run_go_net build -tags llamacpp -trimpath \
    -o "$PARSE_CLI" ./cmd/parse-cli
  [ -x "$BIN" ] || die "构建失败: $BIN 不存在"
}

ensure_binary() {
  local newer
  if [ -x "$BIN" ] && [ -x "$PARSE_CLI" ]; then
    # 架构不符（例如之前误构建成 Rosetta 的 x86_64）或源码有更新都要重建
    if command -v lipo >/dev/null 2>&1; then
      case " $(lipo -archs "$BIN" 2>/dev/null) " in
        *" $TARGET_ARCH "*) ;;
        *) build_binaries; return 0 ;;
      esac
    fi
    newer="$(find "$SERVER_DIR" \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' \) \
      -newer "$BIN" -print -quit 2>/dev/null || true)"
    [ -z "$newer" ] && return 0
    info "检测到源码变更，重新构建" >&2
  fi
  build_binaries
}

# ---------------------------------------------------------------- 进程管理

running_pid() {
  local pid cmd
  [ -f "$PID_FILE" ] || return 1
  pid="$(cat "$PID_FILE" 2>/dev/null || true)"
  [ -n "$pid" ] || return 1
  kill -0 "$pid" 2>/dev/null || return 1
  cmd="$(ps -p "$pid" -o command= 2>/dev/null || true)"
  case "$cmd" in
    *"$BIN"*) printf '%s\n' "$pid" ;;
    *) return 1 ;; # PID 被系统复用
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
      echo "服务进程已退出，最近日志:" >&2
      tail -n 80 "$LOG_FILE" >&2 || true
      return 1
    fi
    if curl -fsS -o /dev/null --max-time 2 "http://127.0.0.1:$PORT/health" 2>/dev/null; then
      return 0
    fi
    if [ $((i % 15)) -eq 0 ]; then
      info "等待模型加载完成... ${i}s"
    fi
    sleep 1
  done
  echo "服务未在 ${READY_TIMEOUT}s 内就绪，最近日志:" >&2
  tail -n 80 "$LOG_FILE" >&2 || true
  return 1
}

service_env() { # 输出服务运行所需的环境变量（每行 KEY=VALUE）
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
  command -v curl >/dev/null 2>&1 || die "未找到 curl"
  ensure_libs
  ensure_binary
  resolve_model
}

start() {
  prepare

  if pid="$(running_pid)"; then
    info "服务已在运行 (PID $pid): http://127.0.0.1:$PORT"
    return 0
  fi
  if port_in_use; then
    die "端口 $PORT 已被占用（可换 HOST_PORT=8081）"
  fi

  mkdir -p "$STATE_DIR"
  {
    echo
    echo "===== $(date '+%Y-%m-%d %H:%M:%S') 启动 (${GPU_LABEL}, arch=${TARGET_ARCH}) ====="
  } >>"$LOG_FILE"

  # bash 3.2 兼容：先把 env 行读进数组
  local -a envs=()
  local line
  while IFS= read -r line; do envs+=("$line"); done < <(service_env)
  local -a extra=()
  # shellcheck disable=SC2206  # EXTRA_ARGS 需要按空格拆分
  [ -n "${EXTRA_ARGS:-}" ] && extra=(${EXTRA_ARGS})

  local -a cmd=(env "${envs[@]}" "$BIN")
  if [ "${#extra[@]}" -gt 0 ]; then cmd+=("${extra[@]}"); fi

  info "模型: $MODEL_PATH"
  info "mmproj: $MMPROJ_PATH"
  info "GPU: $GPU_LABEL (ngl=$(printf '%s\n' "${envs[@]}" | sed -n 's/^MU_MODEL_NGL=//p'))"
  info "日志: $LOG_FILE"

  # Supervisor：子进程崩溃/OOM 后自动重启，保留 env 与信号转发。
  # stop 发送 TERM 给 supervisor，cleanup 先 TERM 再兜底 KILL 子进程。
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

  info "等待服务就绪 (http://127.0.0.1:$PORT/health) ..."
  if wait_ready "$pid"; then
    info "服务已启动: http://127.0.0.1:$PORT"
    echo "   健康检查: curl -i http://127.0.0.1:$PORT/health   # 期望 200"
    echo "   查看日志: ./deployMac.sh logs"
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
  info "前台运行（Ctrl-C 停止）: http://127.0.0.1:$PORT   GPU: $GPU_LABEL"
  exec env "${envs[@]}" "$BIN" ${extra[@]+"${extra[@]}"}
}

stop() {
  local pid i
  if ! pid="$(running_pid)"; then
    rm -f "$PID_FILE"
    info "服务未在运行"
    return 0
  fi
  info "停止服务 (PID $pid) ..."
  kill -TERM "$pid" 2>/dev/null || true
  for ((i = 1; i <= 60; i++)); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 1
  done
  if kill -0 "$pid" 2>/dev/null; then
    warn "优雅退出超时，强制结束"
    kill -KILL "$pid" 2>/dev/null || true
  fi
  rm -f "$PID_FILE"
  info "已停止"
}

status() {
  local pid code
  if pid="$(running_pid)"; then
    echo "进程:     运行中 (PID $pid)"
  else
    echo "进程:     未运行"
  fi
  echo "地址:     http://127.0.0.1:$PORT"
  echo "日志:     $LOG_FILE"
  echo "构建:     $BIN"
  echo "共享库:   $LIBDIR"
  if command -v curl >/dev/null 2>&1; then
    code="$(health_code)"
    echo "/health:  ${code:-无响应}"
  fi
}

logs() {
  [ -f "$LOG_FILE" ] || die "日志文件不存在: $LOG_FILE"
  tail -n 200 -f "$LOG_FILE"
}

doctor() {
  require_darwin
  detect_target
  echo "== 系统"
  echo "   macOS:  $(sw_vers -productVersion 2>/dev/null || echo '?') ($(uname -m))"
  echo "   CPU:    $(sysctl -n machdep.cpu.brand_string 2>/dev/null || echo '?')"
  echo "   性能核: $(sysctl -n hw.perflevel0.logicalcpu 2>/dev/null || echo '?')  总核: $(sysctl -n hw.ncpu 2>/dev/null || echo '?')"
  echo "   内存:   $(( $(sysctl -n hw.memsize 2>/dev/null || echo 0) / 1024 / 1024 / 1024 )) GB"

  echo "== GPU"
  if [ "$PROCESSOR" = "metal" ]; then
    system_profiler SPDisplaysDataType 2>/dev/null \
      | sed -n -E 's/^[[:space:]]+(Chipset Model|Total Number of Cores|Metal[^:]*):[[:space:]]*(.*)$/   \1: \2/p' \
      | head -6 || true
    echo "   目标: Metal, arm64 原生, ngl=${MU_MODEL_NGL:-99}"
  else
    echo "   目标: CPU（Intel Mac 无 Metal 预编译库）"
  fi

  echo "== 工具链"
  find_go
  echo "   Go:     $(GOTOOLCHAIN=local go_bin_version "$GO_BIN") ($GO_BIN)"
  echo "   要求:   $(go_mod_value go)"

  echo "== 共享库 ($LIBDIR)"
  if [ -d "$LIBDIR" ]; then
    local f archs
    for f in "$LIBDIR"/libllama.dylib "$LIBDIR"/libggml.dylib "$LIBDIR"/libggml-metal.dylib "$LIBDIR"/libmtmd.dylib; do
      [ -f "$f" ] || { echo "   缺失: $(basename "$f")"; continue; }
      archs="$(lipo -archs "$f" 2>/dev/null || echo '?')"
      echo "   $(basename "$f")  [$archs]"
    done
    libs_ok && echo "   状态: OK" || echo "   状态: 需要重新下载（./deployMac.sh build）"
  else
    echo "   目录不存在（./deployMac.sh build 会下载）"
  fi

  echo "== 二进制"
  if [ -x "$BIN" ]; then
    echo "   $BIN [$(lipo -archs "$BIN" 2>/dev/null || echo '?')]"
  else
    echo "   未构建"
  fi

  echo "== 模型"
  if find_model 2>/dev/null; then
    echo "   $MODEL_PATH"
    echo "   $MMPROJ_PATH"
    du -h "$MODEL_PATH" "$MMPROJ_PATH" 2>/dev/null | sed 's/^/   /' || true
  else
    echo "   未找到（MODEL_ROOT=$MODEL_ROOT）"
  fi

  echo "== 服务"
  status
}

clean() {
  stop
  rm -rf "$BIN_DIR" "$LIBDIR" "$STATE_DIR"
  info "已删除 $BIN_DIR、$LIBDIR、$STATE_DIR"
}

case "${1:-up}" in
  up|start)   start ;;
  fg|run)     run_fg ;;
  down|stop)  stop ;;
  restart)    stop; start ;;
  logs)       logs ;;
  status|ps)  status ;;
  build)      require_darwin; detect_target; ensure_libs; build_binaries; info "构建完成" ;;
  doctor)     doctor ;;
  clean)      clean ;;
  -h|--help|help)
    awk 'NR > 1 { if ($0 !~ /^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
    ;;
  *) die "未知命令: $1（可用: up|fg|down|restart|logs|status|build|doctor|clean）" ;;
esac