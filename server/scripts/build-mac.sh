#!/usr/bin/env bash
# build-mac.sh — native macOS (Apple Silicon / Metal) build.
# Outputs: bin/mineru-api, bin/parse-cli (CGO_ENABLED=0) + llama.cpp Metal shared libraries under lib/.
# Requires: Go >= 1.26 (declared in go.mod). No Xcode/cmake needed — shared libraries come from yzma's official prebuilt downloads;
#       building from source (make setup) requires Xcode CLT + cmake.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

YZMA_VERSION=$(go list -m -f '{{.Version}}' github.com/hybridgroup/yzma)
# Bindings and libraries must match: when go.mod upgrades yzma, update the pin here and LLAMA_UPSTREAM together,
# otherwise new bindings + old libraries read args at llama_init_from_model through a mismatched struct (no error, just wrong values).
YZMA_PIN="${YZMA_PIN:-v1.35.0}"
if [ "$YZMA_VERSION" != "$YZMA_PIN" ]; then
  echo "error: go.mod uses yzma ${YZMA_VERSION}, but the script pins bindings at ${YZMA_PIN}. When upgrading llama.cpp, update YZMA_PIN and LLAMA_UPSTREAM together." >&2
  exit 1
fi
LIBDIR="${LIBDIR:-$PWD/lib}"
mkdir -p "$LIBDIR" bin

LLAMA_VERSION="${LLAMA_VERSION:-v1.1.1}"
LLAMA_UPSTREAM="${LLAMA_UPSTREAM:-b12977}"
# yzma install considers a library "installed" based only on file existence, silently skipping when an old library with the same dylib name exists.
# Here we check the install record and reinstall with --upgrade if versions differ.
installed="$(grep -oE '"(upstream_tag|tag)": *"b[0-9]+"' "$LIBDIR/yzma-install.json" 2>/dev/null \
  | grep -oE 'b[0-9]+' | head -1 || true)"
if [ "$installed" = "$LLAMA_UPSTREAM" ] && [ -f "$LIBDIR/libllama.dylib" ] && [ -f "$LIBDIR/libmtmd.dylib" ]; then
  echo "== shared libraries already at llama.cpp ${LLAMA_VERSION} (${LLAMA_UPSTREAM}), skipping download"
else
  echo "== downloading llama.cpp shared libraries (metal, yzma ${YZMA_VERSION}, llama.cpp ${LLAMA_VERSION} / ${LLAMA_UPSTREAM}) -> ${LIBDIR}"
  UPGRADE=""
  [ -n "$(ls -A "$LIBDIR" 2>/dev/null || true)" ] && UPGRADE="--upgrade"
  # shellcheck disable=SC2086  # UPGRADE is a single switch, intentionally word-split
  go run "github.com/hybridgroup/yzma@${YZMA_VERSION}" install \
    --lib "$LIBDIR" --processor metal --os darwin --version "$LLAMA_UPSTREAM" $UPGRADE
fi

echo "== building Go binaries (-tags llamacpp)"
CGO_ENABLED=0 go build -tags llamacpp -o bin/mineru-api ./cmd/mineru-api
CGO_ENABLED=0 go build -tags llamacpp -o bin/parse-cli ./cmd/parse-cli

cat <<EOF

Build complete. Example run (full GPU offload):

  MU_MODEL_BACKEND=yzma \\
  MU_MODEL_LIB_DIR=$LIBDIR \\
  MU_MODEL_PATH=<repo>/model/models--mradermacher--MinerU2.5-Pro-2604-1.2B-GGUF/snapshots/*/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \\
  MU_MODEL_MMPROJ=<repo>/model/.../MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf \\
  MU_MODEL_NGL=99 \\
  ./bin/mineru-api

First use parse-cli to verify model loading and parse quality:

  ./bin/parse-cli -backend yzma -input testdata/sample.png -model ... -mmproj ...
EOF
