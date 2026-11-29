#!/usr/bin/env bash
set -euo pipefail

# Serves MyHarness-Sys1-1.7B-GRPO on Apple Silicon Metal (<=1.2 GB RAM with 8K q8_0 KV cache).
# Override model path with: SYS1_GGUF=/path/to/model.gguf ./scripts/serve-sys1.sh
MODEL="${SYS1_GGUF:-./models/myharness-sys1-1.7b-grpo-iq4_xs.gguf}"
PORT="${SYS1_PORT:-8080}"

if [[ ! -f "$MODEL" ]]; then
  echo "Model not found at $MODEL"
  echo "Copy it from prithvi first:"
  echo "  mkdir -p models"
  echo "  scp prithvi:/mnt/bigdisk/netgen/prism_8b/gguf/myharness-sys1-1.7b-grpo-iq4_xs.gguf models/"
  exit 1
fi

exec llama-server -m "$MODEL" \
  -ngl 99 -fa on -c 8192 -ctk q8_0 -ctv q8_0 \
  --jinja --reasoning-budget 0 --cache-reuse 256 --host 127.0.0.1 --port "$PORT"
