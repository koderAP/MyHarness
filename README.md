# MyHarness

A cost-aware Go control plane (`harnessd` + `harness` CLI) for running coding agents (Codex CLI, Claude Code, Cursor Agent, and local models) behind a single adapter interface, backed by an append-only SQLite WAL event log, isolated git worktrees, and live hard budget enforcement.

> **Status:** M0 + Cost Foundation shipped (Apache-2.0). Actively building through December 2026 — see [harness-implementation-plan.md](harness-implementation-plan.md) and [harness-resource-vault.md](harness-resource-vault.md).

## Why MyHarness?

- **Hard USD & token budget caps:** Monitors every model turn live and immediately kills the agent process group (`SIGTERM` → `SIGKILL`) the moment `--max-usd` or `--max-tokens` is breached.
- **Prompt-cache visibility:** Tracks `input_tokens`, `cached_input_tokens`, cache hit rate %, and exact **USD saved by caching** per run and per model.
- **Durable append-only event log:** Every run lands in SQLite WAL (`events`, `raw_events`, `checkpoints`) with SHA-256 hash chaining, deterministic projection rebuilds (`harness reproject`), and crash-safe resume (`harness resume`).
- **Isolated git worktrees & hidden-ref checkpoints:** Each run gets its own `harness/<task>/<run>` worktree and snapshots working-tree state to `refs/harness/<run>/<seq>` without polluting branch history.
- **Zero-cost local model accounting:** Local endpoints (`ollama/*`, `mlx/*`, `local/*`) price at `$0.0000` alongside cloud models in the same ledger.

## Screenshots

### 1. Isolated Worktree Run & Live Hard Budget Cap
![Isolated Worktree Run and Live Budget Guard](docs/screenshots/01-run-and-budget-guard.png)

### 2. Run Status & Per-Model Cost / Cache-Savings Ledger
![Run Status and Cost Ledger](docs/screenshots/02-cost-ledger-and-status.png)

### 3. Append-Only Event Log & Go Test Suite
![Append-Only Event Log and Go Tests](docs/screenshots/03-event-log-and-tests.png)

## Quick Start

```bash
# Build daemon and CLI (pure Go, no CGO required)
go build -o bin/harnessd ./cmd/harnessd
go build -o bin/harness  ./cmd/harness

# Run a task with a hard $0.50 budget cap (standalone or via harnessd)
./bin/harness run --prompt "Audit pricing.go and run tests" --model gpt-5.3-codex --max-usd 0.50

# Or run the long-lived daemon in another terminal
./bin/harnessd

# Inspect runs, per-model spend & cache savings, and event logs
./bin/harness status
./bin/harness cost
./bin/harness logs <run_id> --follow
./bin/harness resume <run_id> --prompt "Continue"
./bin/harness reproject <run_id>
```

## Architecture

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the full component diagram, run lifecycle sequence diagram, and week-by-week December 2026 plan.

```mermaid
flowchart TD
  CLI["harness CLI (Built)"] --> RPC["harnessd Unix JSON-RPC (Built)"]
  ED["Zed / JetBrains via ACP (M2)"] -.-> RPC
  RPC --> ENG["Run Engine & Live Budget Guard (Built)"]
  ENG --> DB[("SQLite WAL Event Store + Projections (Built)")]
  ENG --> WT["Git Worktrees & Hidden-Ref Checkpoints (Built)"]
  ENG --> AD["AgentAdapter Registry (Built)"]
  AD --> CX["Codex CLI (Built)"]
  AD --> CC["Claude Code (Built)"]
  AD --> CU["Cursor Agent (Built)"]
  AD --> NL["Native Local Loop: Ollama / llama.cpp / MLX + Seatbelt (Built)"]
```

```text
cmd/
  harness/          CLI client (auto-connects to harnessd or runs embedded)
  harnessd/         Long-lived Unix-socket JSON-RPC daemon + crash recovery
internal/
  events/           Canonical event schema + SHA-256 hash chain
  store/            SQLite WAL store (events, raw_events, checkpoints, projections)
  cost/             Versioned pricing table, cache savings math, live BudgetEnforcer
  worktree/         Git worktree isolation + hidden-ref checkpoint/restore
  adapter/          Stable AgentAdapter interface + registry
    codex/          Codex CLI (`codex exec --json`) streaming adapter + golden tests
  daemon/           Control-plane Engine + Unix-socket JSON-RPC server
```

## Roadmap (December 2026)

- [x] **M0 + Cost Foundation:** Go control plane, SQLite WAL event store, git worktrees, Codex thin adapter, versioned pricing table, live hard budget caps
- [x] **M1:** Claude Code (`claude -p`) and Cursor (`agent -p`) thin adapters, `harness diff <runA> <runB>`, live streaming CLI output, GitHub Actions CI
- [x] **M2a (Harness MCP Server):** `harness mcp` stdio server exposing `repo_map`, `search_code`, `cost_summary`, and `$0` ACON `compress_log` to Claude Code / Codex / Cursor / Zed
- [x] **M2b (Policy + ACP):** Policy engine (`internal/policy`, blocks `.git`/`.env`/`git push`/`sudo`) + `harness acp` stdio agent for Zed and JetBrains
- [x] **M3a:** Native local-model loop (Ollama / llama.cpp Metal / MLX-LM), 5-tool ACI with syntax guardrails, macOS Seatbelt sandbox, deterministic observation masking & output spilling
- [x] **M3b (Repo Map):** Zero-CGO AST symbol map (`harness repomap`, `--repomap` flag on `run`/`route`, default ON for `route`)
- [x] **M4 (Evals + Dashboard + SFT Export):** Harbor `BaseInstalledAgent` wrapper (`evals/harbor_agent.py`), 5-task private repo eval runner (`make eval-private`), read-only web cost/trace dashboard (`harness web`), and `harness export-sft` for 1B model distillation
- [x] **M5 (Cost Router + Best-of-N + Sys1 1.7B):** Integrated `local/myharness-sys1` (`MyHarness-Sys1-1.7B-GRPO`), 3-tier `harness route --sys1-router --acon`, parallel `harness bestof` fan-out picking the cheapest passing worktree, and `scripts/serve-sys1.sh` / `scripts/bench-sys1.sh`

## License

Apache-2.0 — see [LICENSE](LICENSE) and [CONTRIBUTING.md](CONTRIBUTING.md).
