#!/usr/bin/env bash
set -euo pipefail

# Smoke-benchmarks local/myharness-sys1 vs ollama/qwen3:4b (and optional codex)
# on a read-only repo localization/Q&A task, then prints `harness diff` and `harness cost`.
PROMPT="${1:-Explain how BudgetEnforcer works in internal/cost/budget.go}"

echo "==> Running local/myharness-sys1 (llama-server @ ${MYHARNESS_SYS1_BASE_URL:-http://127.0.0.1:8080/v1})"
OUT_SYS1=$(./bin/harness run --backend native --model local/myharness-sys1 --sandbox read-only --prompt "$PROMPT" | tee /dev/stderr)
RUN_SYS1=$(echo "$OUT_SYS1" | grep -Eo 'run-[a-f0-9]{8}' | tail -n 1)

echo ""
echo "==> Running ollama/qwen3:4b"
OUT_Q4=$(./bin/harness run --backend native --model ollama/qwen3:4b --sandbox read-only --prompt "$PROMPT" | tee /dev/stderr)
RUN_Q4=$(echo "$OUT_Q4" | grep -Eo 'run-[a-f0-9]{8}' | tail -n 1)

echo ""
echo "==> Side-by-side comparison (harness diff $RUN_SYS1 $RUN_Q4)"
./bin/harness diff "$RUN_SYS1" "$RUN_Q4"

echo ""
echo "==> Cumulative cost & cache-savings ledger"
./bin/harness cost
