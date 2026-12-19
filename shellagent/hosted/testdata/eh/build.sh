#!/bin/sh
# Rebuilds eh.wasm. WASI_SDK defaults to a wasi-sdk 35 install; the
# exception-handling builds of libc++, libc++abi and libunwind live in
# share/wasi-sysroot/lib/wasm32-wasip1/eh/.
set -eu
WASI_SDK=${WASI_SDK:-$HOME/workspace/tools/wasi-sdk-35.0-arm64-macos}
cd "$(dirname "$0")"
"$WASI_SDK/bin/clang++" --target=wasm32-wasip1 -O2 \
  -fwasm-exceptions -mllvm -wasm-use-legacy-eh=false \
  -mexec-model=reactor \
  -L"$WASI_SDK/share/wasi-sysroot/lib/wasm32-wasip1/eh" -lunwind \
  -Wl,--strip-all \
  -o eh.wasm eh.cpp
