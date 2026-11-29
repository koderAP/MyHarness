# MyHarness Evaluations (Terminal-Bench 2.0/2.1 & SWE-bench Pro V2)

MyHarness benchmarks `(model, harness, budget)` triples via [Harbor](https://github.com/harbor-framework/harbor) so you can measure true **harness lift** (`pass@1` and `$/solved task`) against neutral baselines like `Terminus 2`.

## Prerequisites (macOS Apple Silicon)

1. Install a Linux container runtime (OrbStack recommended on Apple Silicon):
   ```bash
   brew install --cask orbstack
   ```
2. Install Harbor:
   ```bash
   uv tool install harbor
   ```
3. Build the static Linux `harness` binary (zero CGO):
   ```bash
   make eval-build-linux
   ```

## Running a 10-Task Terminal-Bench 2.0 Smoke Test

```bash
# Evaluate MyHarness's native loop against a cheap/local or frontier model
HARNESS_EVAL_BACKEND=native \
HARNESS_EVAL_MODEL=gpt-5-mini \
HARNESS_EVAL_MAX_USD=0.50 \
make eval-tb-smoke
```

Compare directly against Harbor's neutral reference harness (`terminus-2`) on the exact same model and task slice to measure harness lift:

```bash
harbor run --dataset terminal-bench@2.0 --n-tasks 10 --agent terminus-2 --model gpt-5-mini
```

## Exporting Training Trajectories for a 1B System-1 Model

Every run recorded in `.harness/harness.db` can be exported directly into OpenAI / `mlx-lm` tool-calling JSONL:

```bash
make export-sft
# Writes .harness/sft-trajectories.jsonl with deterministic observation masking enabled
```
