#!/usr/bin/env bash
set -euo pipefail

# Serves MyHarness-Sys1-1.7B-GRPO on Apple Silicon Metal (8K q8_0 KV cache, single slot for max tok/s).
# Prefers Q4_K_M (faster Metal matmul kernels), falling back to IQ4_XS.
if [[ -n "${SYS1_GGUF:-}" ]]; then
  MODEL="$SYS1_GGUF"
elif [[ -f "./models/myharness-sys1-1.7b-grpo-q4_k_m.gguf" ]]; then
  MODEL="./models/myharness-sys1-1.7b-grpo-q4_k_m.gguf"
else
  MODEL="./models/myharness-sys1-1.7b-grpo-iq4_xs.gguf"
fi
PORT="${SYS1_PORT:-8080}"

if [[ ! -f "$MODEL" ]]; then
  echo "Model not found at $MODEL"
  echo "Copy it from prithvi first:"
  echo "  mkdir -p models"
  echo "  rsync -P prithvi:/mnt/bigdisk/netgen/prism_8b/gguf/myharness-sys1-1.7b-grpo-q4_k_m.gguf models/"
  exit 1
fi

exec llama-server -m "$MODEL" \
  -ngl 99 -fa on -np 1 -c 8192 -ctk q8_0 -ctv q8_0 \
  --jinja --reasoning-budget 0 --cache-reuse 256 --host 127.0.0.1 --port "$PORT"
