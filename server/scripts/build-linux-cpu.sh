#!/usr/bin/env bash
# build-linux-cpu.sh — Linux 纯 CPU 原生构建（不用 Docker 时）。
# 产出: bin/mineru-api、bin/parse-cli + lib/ 下 llama.cpp CPU 共享库。
# CUDA 机器: PROCESSOR=cuda-12 ./scripts/build-linux-cpu.sh
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

YZMA_VERSION=$(go list -m -f '{{.Version}}' github.com/hybridgroup/yzma)
PROCESSOR="${PROCESSOR:-cpu}"          # cpu | cuda-12 | cuda-13 | vulkan
LIBDIR="${LIBDIR:-$PWD/lib}"
mkdir -p "$LIBDIR" bin

echo "== 下载 llama.cpp 共享库 (${PROCESSOR}, ${YZMA_VERSION}) -> ${LIBDIR}"
go run "github.com/hybridgroup/yzma@${YZMA_VERSION}" install \
  --lib "$LIBDIR" --processor "$PROCESSOR" --os linux

echo "== 构建 Go 二进制 (-tags llamacpp)"
CGO_ENABLED=0 go build -tags llamacpp -o bin/mineru-api ./cmd/mineru-api
CGO_ENABLED=0 go build -tags llamacpp -o bin/parse-cli ./cmd/parse-cli

NGL=0
[ "$PROCESSOR" != "cpu" ] && NGL=99
cat <<EOF

构建完成。运行示例:

  MU_MODEL_BACKEND=yzma \\
  MU_MODEL_LIB_DIR=$LIBDIR \\
  MU_MODEL_PATH=/models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \\
  MU_MODEL_MMPROJ=/models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \\
  MU_MODEL_NGL=$NGL \\
  ./bin/mineru-api

运行依赖: libstdc++6、libgomp1（CUDA 版另需匹配的驱动/runtime）。
EOF
