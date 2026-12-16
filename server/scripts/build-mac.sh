#!/usr/bin/env bash
# build-mac.sh — macOS (Apple Silicon / Metal) 原生构建。
# 产出: bin/mineru-api、bin/parse-cli（CGO_ENABLED=0）+ lib/ 下 llama.cpp Metal 共享库。
# 依赖: Go >= 1.26（go.mod 声明）。无需 Xcode/cmake —— 共享库为 yzma 官方预编译下载；
#       如需自编（make setup）才需要 Xcode CLT + cmake。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

YZMA_VERSION=$(go list -m -f '{{.Version}}' github.com/hybridgroup/yzma)
LIBDIR="${LIBDIR:-$PWD/lib}"
mkdir -p "$LIBDIR" bin

echo "== 下载 llama.cpp 共享库 (metal, ${YZMA_VERSION}) -> ${LIBDIR}"
go run "github.com/hybridgroup/yzma@${YZMA_VERSION}" install \
  --lib "$LIBDIR" --processor metal --os darwin

echo "== 构建 Go 二进制 (-tags llamacpp)"
CGO_ENABLED=0 go build -tags llamacpp -o bin/mineru-api ./cmd/mineru-api
CGO_ENABLED=0 go build -tags llamacpp -o bin/parse-cli ./cmd/parse-cli

cat <<EOF

构建完成。运行示例（GPU 全量 offload）:

  MU_MODEL_BACKEND=yzma \\
  MU_MODEL_LIB_DIR=$LIBDIR \\
  MU_MODEL_PATH=<repo>/model/models--mradermacher--MinerU2.5-Pro-2604-1.2B-GGUF/snapshots/*/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \\
  MU_MODEL_MMPROJ=<repo>/model/.../MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \\
  MU_MODEL_NGL=99 \\
  ./bin/mineru-api

先用 parse-cli 验证模型加载与解析质量:

  ./bin/parse-cli -backend yzma -input testdata/sample.png -model ... -mmproj ...
EOF
