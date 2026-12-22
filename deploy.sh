#!/usr/bin/env bash
# MinerU2.5 document parsing service -- CUDA image deploy script
#
# Usage:
#   ./deploy.sh              # start the service (same as up)
#   ./deploy.sh up           # no build; start directly from the existing image
#   ./deploy.sh down         # stop and remove the container
#   ./deploy.sh restart      # down + up
#   ./deploy.sh logs         # follow logs
#   ./deploy.sh status       # show container / health status
#   ./deploy.sh build        # rebuild the image
#
# Environment variable overrides:
#   IMAGE=mineru_local:latest   CONTAINER=mineru-api   HOST_PORT=8080
#   MODEL_ROOT=<repo>/model     model root directory (defaults to auto-locating the snapshot dir in HF cache layout)
#   MODEL_DIR=<dir>             directory containing gguf directly (skips auto lookup)
#   MAIN_GGUF / MMPROJ_GGUF     model filenames (defaults below)
#   GPUS=all                    passed to docker run --gpus (set to empty string to disable GPU)
#   READY_TIMEOUT=120           seconds to wait for /health readiness
#   EXTRA_ARGS="..."            extra args appended to docker run (split on spaces)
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
GPUS="${GPUS-all}"   # Note: GPUS= means explicitly empty (for CPU-only debugging)

die() { echo "ERROR: $*" >&2; exit 1; }
info() { echo "==> $*"; }

# Find the directory that actually contains the gguf: may be $MODEL_ROOT itself, or snapshots/<hash> in the HF cache
resolve_model_dir() {
  if [ -n "$MODEL_DIR" ]; then
    [ -f "$MODEL_DIR/$MAIN_GGUF" ] || die "$MAIN_GGUF not found under $MODEL_DIR"
    [ -f "$MODEL_DIR/$MMPROJ_GGUF" ] || die "$MMPROJ_GGUF not found under $MODEL_DIR"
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

  die "Cannot find $MAIN_GGUF / $MMPROJ_GGUF under $MODEL_ROOT; specify with MODEL_DIR=<dir>"
}

# Common parent directory of two paths
common_parent() {
  local a="$1" b="$2"
  while [ "$a" != "/" ] && [ "$a" != "$b" ] && [ "${b#"$a"/}" = "$b" ]; do
    a="$(dirname "$a")"
  done
  printf '%s\n' "$a"
}

# Derive the mount point and in-container paths.
# gguf files in the HF cache are usually symlinks into blobs/; mounting only the snapshots/ directory
# breaks the links inside the container, so resolve the symlinks' real paths here and mount their common parent directory.
resolve_mount() {
  local dir="$1" main_real proj_real mount
  main_real="$(readlink -f "$dir/$MAIN_GGUF" 2>/dev/null)" || true
  proj_real="$(readlink -f "$dir/$MMPROJ_GGUF" 2>/dev/null)" || true
  [ -n "$main_real" ] && [ -f "$main_real" ] || die "$dir/$MAIN_GGUF does not exist (symlink target missing)"
  [ -n "$proj_real" ] && [ -f "$proj_real" ] || die "$dir/$MMPROJ_GGUF does not exist (symlink target missing)"

  if [[ "$main_real" == "$dir"/* && "$proj_real" == "$dir"/* ]]; then
    mount="$dir"
  else
    mount="$(common_parent "$(dirname "$main_real")" "$(dirname "$proj_real")")"
    case "$mount" in
      ""|"/") die "Cannot determine model mount directory ($main_real / $proj_real)" ;;
    esac
  fi

  MOUNT_SRC="$mount"
  REL_MAIN="${main_real#"$mount"/}"
  REL_MMPROJ="${proj_real#"$mount"/}"
}

wait_ready() {
  local url="http://127.0.0.1:$HOST_PORT/health" i
  for i in $(seq 1 "${READY_TIMEOUT:-120}"); do
    # A 200 from /health means the model is fully loaded (503 means the engine is not yet available)
    if command -v curl >/dev/null 2>&1 && curl -fsS -o /dev/null "$url" 2>/dev/null; then
      return 0
    fi
    if docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$CONTAINER" 2>/dev/null \
        | grep -qx healthy; then
      return 0
    fi
    # No point waiting if the container has exited
    docker ps --format '{{.Names}}' | grep -qx "$CONTAINER" || return 1
    sleep 1
  done
  return 1
}

up() {
  command -v docker >/dev/null 2>&1 || die "docker not found"
  docker image inspect "$IMAGE" >/dev/null 2>&1 \
    || die "Image $IMAGE does not exist; run first: ./deploy.sh build"

  local model_dir
  model_dir="$(resolve_model_dir)"
  resolve_mount "$model_dir"

  info "Image: $IMAGE"
  info "Container: $CONTAINER"
  info "Model mount: $MOUNT_SRC -> /models"
  info "Main model: /models/$REL_MAIN"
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
    # Override the image's built-in health probe; consistently use /health without a version prefix
    --health-cmd "curl -fsS http://localhost:8080/health || exit 1"
    --health-interval 30s
    --health-timeout 5s
    --health-retries 3
    --health-start-period 120s
  )
  [ -n "$GPUS" ] && args+=(--gpus "$GPUS")
  # shellcheck disable=SC2206  # EXTRA_ARGS needs to be split on spaces
  [ -n "${EXTRA_ARGS:-}" ] && args+=(${EXTRA_ARGS})

  docker run "${args[@]}" "$IMAGE" >/dev/null

  info "Waiting for model to finish loading (http://127.0.0.1:$HOST_PORT/health) ..."
  if wait_ready; then
    info "Service started: http://127.0.0.1:$HOST_PORT"
    echo "   Readiness check: curl -i http://127.0.0.1:$HOST_PORT/health   # expect 200"
    echo "   View logs: ./deploy.sh logs"
  else
    echo "Service was not ready within the expected time; recent log:" >&2
    docker logs --tail 100 "$CONTAINER" >&2 || true
    exit 1
  fi
}

down() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 && info "Stopped and removed container $CONTAINER" \
    || info "Container $CONTAINER does not exist"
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
    echo "/health: ${code:-no response}"
  fi
}

build() {
  [ -d "$SERVER_DIR" ] || die "Cannot find build directory $SERVER_DIR"
  info "Building $IMAGE (in $SERVER_DIR)"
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
  *) die "Unknown command: $1 (available: up|down|restart|logs|status|build)" ;;
esac
