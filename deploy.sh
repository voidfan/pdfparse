#!/usr/bin/env bash
# MinerU2.5 文档解析服务 —— CUDA 镜像部署脚本
#
# 用法:
#   ./deploy.sh              # 启动服务（等同 up）
#   ./deploy.sh up           # 构建无关，直接用已有镜像启动
#   ./deploy.sh down         # 停止并删除容器
#   ./deploy.sh restart      # down + up
#   ./deploy.sh logs         # 跟踪日志
#   ./deploy.sh status       # 查看容器/健康状态
#   ./deploy.sh build        # 重新构建镜像
#
# 可用环境变量覆盖:
#   IMAGE=mineru_local:latest   CONTAINER=mineru-api   HOST_PORT=8080
#   MODEL_ROOT=<repo>/model     模型根目录（默认自动在 HF 缓存布局里找快照目录）
#   MODEL_DIR=<dir>             直接包含 gguf 的目录（跳过自动查找）
#   MAIN_GGUF / MMPROJ_GGUF     模型文件名（默认见下）
#   GPUS=all                    传给 docker run --gpus（设为空字符串则不启用 GPU）
#   READY_TIMEOUT=120           等待 /health 就绪的秒数
#   EXTRA_ARGS="..."            追加给 docker run 的参数（按空格拆分）
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SERVER_DIR="$REPO_DIR/server"

IMAGE="${IMAGE:-mineru_local:latest}"
CONTAINER="${CONTAINER:-mineru-api}"
HOST_PORT="${HOST_PORT:-8080}"
MODEL_ROOT="${MODEL_ROOT:-$REPO_DIR/model}"
MODEL_DIR="${MODEL_DIR:-}"
MAIN_GGUF="${MAIN_GGUF:-MinerU2.5-Pro-2604-1.2B.Q8_0.gguf}"
MMPROJ_GGUF="${MMPROJ_GGUF:-MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf}"
GPUS="${GPUS-all}"   # 注意: GPUS= 表示显式置空（纯 CPU 调试用）

die() { echo "错误: $*" >&2; exit 1; }
info() { echo "==> $*"; }

# 找到真正包含 gguf 的目录：可能是 $MODEL_ROOT 本身，也可能是 HF 缓存里的 snapshots/<hash>
resolve_model_dir() {
  if [ -n "$MODEL_DIR" ]; then
    [ -f "$MODEL_DIR/$MAIN_GGUF" ] || die "$MODEL_DIR 下没有 $MAIN_GGUF"
    [ -f "$MODEL_DIR/$MMPROJ_GGUF" ] || die "$MODEL_DIR 下没有 $MMPROJ_GGUF"
    printf '%s\n' "$MODEL_DIR"
    return 0
  fi

  if [ -f "$MODEL_ROOT/$MAIN_GGUF" ] && [ -f "$MODEL_ROOT/$MMPROJ_GGUF" ]; then
    printf '%s\n' "$MODEL_ROOT"
    return 0
  fi

  local hit
  hit="$(find "$MODEL_ROOT" -maxdepth 6 -name "$MAIN_GGUF" -print -quit 2>/dev/null || true)"
  if [ -n "$hit" ] && [ -f "$(dirname "$hit")/$MMPROJ_GGUF" ]; then
    dirname "$hit"
    return 0
  fi

  die "在 $MODEL_ROOT 下找不到 $MAIN_GGUF / $MMPROJ_GGUF，请用 MODEL_DIR=<目录> 指定"
}

# 两个路径的公共父目录
common_parent() {
  local a="$1" b="$2"
  while [ "$a" != "/" ] && [ "$a" != "$b" ] && [ "${b#"$a"/}" = "$b" ]; do
    a="$(dirname "$a")"
  done
  printf '%s\n' "$a"
}

# 推导挂载点与容器内路径。
# HF 缓存里的 gguf 通常是指向 blobs/ 的软链，只挂 snapshots/ 目录会在容器内断链，
# 所以这里解析软链真实路径，挂载它们共同的父目录。
resolve_mount() {
  local dir="$1" main_real proj_real mount
  main_real="$(readlink -f "$dir/$MAIN_GGUF" 2>/dev/null)" || true
  proj_real="$(readlink -f "$dir/$MMPROJ_GGUF" 2>/dev/null)" || true
  [ -n "$main_real" ] && [ -f "$main_real" ] || die "$dir/$MAIN_GGUF 不存在（软链目标缺失）"
  [ -n "$proj_real" ] && [ -f "$proj_real" ] || die "$dir/$MMPROJ_GGUF 不存在（软链目标缺失）"

  if [[ "$main_real" == "$dir"/* && "$proj_real" == "$dir"/* ]]; then
    mount="$dir"
  else
    mount="$(common_parent "$(dirname "$main_real")" "$(dirname "$proj_real")")"
    case "$mount" in
      ""|"/") die "无法确定模型挂载目录（$main_real / $proj_real）" ;;
    esac
  fi

  MOUNT_SRC="$mount"
  REL_MAIN="${main_real#"$mount"/}"
  REL_MMPROJ="${proj_real#"$mount"/}"
}

wait_ready() {
  local url="http://127.0.0.1:$HOST_PORT/health" i
  for i in $(seq 1 "${READY_TIMEOUT:-120}"); do
    # /health 返回 200 才表示模型已加载完成（503 表示引擎尚不可用）
    if command -v curl >/dev/null 2>&1 && curl -fsS -o /dev/null "$url" 2>/dev/null; then
      return 0
    fi
    if docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$CONTAINER" 2>/dev/null \
        | grep -qx healthy; then
      return 0
    fi
    # 容器已退出就没必要再等
    docker ps --format '{{.Names}}' | grep -qx "$CONTAINER" || return 1
    sleep 1
  done
  return 1
}

up() {
  command -v docker >/dev/null 2>&1 || die "未找到 docker"
  docker image inspect "$IMAGE" >/dev/null 2>&1 \
    || die "镜像 $IMAGE 不存在，请先执行: ./deploy.sh build"

  local model_dir
  model_dir="$(resolve_model_dir)"
  resolve_mount "$model_dir"

  info "镜像: $IMAGE"
  info "容器: $CONTAINER"
  info "模型挂载: $MOUNT_SRC -> /models"
  info "主模型: /models/$REL_MAIN"
  info "mmproj: /models/$REL_MMPROJ"

  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true

  local args=(
    -d
    --name "$CONTAINER"
    --restart unless-stopped
    -p "${HOST_PORT}:8080"
    -v "$MOUNT_SRC:/models:ro"
    -e "MU_MODEL_PATH=/models/$REL_MAIN"
    -e "MU_MODEL_MMPROJ=/models/$REL_MMPROJ"
    # 覆盖镜像内建的健康探针，统一走无版本前缀的 /health
    --health-cmd "curl -fsS http://localhost:8080/health || exit 1"
    --health-interval 30s
    --health-timeout 5s
    --health-retries 3
    --health-start-period 120s
  )
  [ -n "$GPUS" ] && args+=(--gpus "$GPUS")
  # shellcheck disable=SC2206  # EXTRA_ARGS 需要按空格拆分
  [ -n "${EXTRA_ARGS:-}" ] && args+=(${EXTRA_ARGS})

  docker run "${args[@]}" "$IMAGE" >/dev/null

  info "等待模型加载完成 (http://127.0.0.1:$HOST_PORT/health) ..."
  if wait_ready; then
    info "服务已启动: http://127.0.0.1:$HOST_PORT"
    echo "   就绪检查: curl -i http://127.0.0.1:$HOST_PORT/health   # 期望 200"
    echo "   查看日志: ./deploy.sh logs"
  else
    echo "服务未在预期时间内就绪，最近日志:" >&2
    docker logs --tail 100 "$CONTAINER" >&2 || true
    exit 1
  fi
}

down() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 && info "已停止并删除容器 $CONTAINER" \
    || info "容器 $CONTAINER 不存在"
}

logs() {
  docker logs -f --tail 200 "$CONTAINER"
}

status() {
  docker ps -a --filter "name=^/${CONTAINER}$" \
    --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}'
  echo
  if command -v curl >/dev/null 2>&1; then
    local code
    code="$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$HOST_PORT/health" || true)"
    echo "/health: ${code:-无响应}"
  fi
}

build() {
  [ -d "$SERVER_DIR" ] || die "找不到构建目录 $SERVER_DIR"
  info "构建 $IMAGE（在 $SERVER_DIR）"
  ( cd "$SERVER_DIR" \
    && docker build -f deploy/docker/Dockerfile.cuda.sf -t "$IMAGE" . )
}

case "${1:-up}" in
  up|start)   up ;;
  down|stop)  down ;;
  restart)    down; up ;;
  logs)       logs ;;
  status|ps)  status ;;
  build)      build ;;
  *) die "未知命令: $1（可用: up|down|restart|logs|status|build）" ;;
esac
