# MyHarness Architecture & December 2026 Plan

> Living document maintained alongside the codebase. Diagrams distinguish **Built (M0)** from **Planned (M1–M5)**.

## System Architecture

```mermaid
flowchart TD
  subgraph UX["User & Editor Surfaces"]
    CLI["harness CLI (Built)"]
    TUI["Read-Only Web Cost & Trace Dashboard: harness web (Built)"]
    ED["Editors: Zed / JetBrains via harness acp (Built)"]
  end

  subgraph CP["Control Plane — harnessd (Go)"]
    RPC["Unix Socket JSON-RPC 2.0 (Built)"]
    ENG["Run Engine & Supervisor (Built)"]
    BUD["Live Budget Enforcer: MaxUSD / MaxTokens (Built)"]
    PRC["Versioned Price Table & Cache Math (Built)"]
    WT["Git Worktree & Hidden-Ref Checkpoints (Built)"]
    POL["Policy Engine: Path & Command Guardrails (Built)"]
    RTR["3-Tier Router + Best-of-N Verifier: harness route / bestof (Built)"]
    CTX["Context: AST Repo Map + Observation Masking + ACON + Blob Spilling (Built)"]
    EXP["SFT Trajectory Exporter: harness export-sft (Built)"]
  end

  subgraph STORE["Durable State"]
    DB[("SQLite WAL: events, raw_events, checkpoints (Built)")]
    PROJ[("Projections: runs, usage_by_model, files_touched (Built)")]
  end

  subgraph AD["Adapter Layer — AgentAdapter Interface (Built)"]
    CX["Codex CLI: codex exec --json (Built)"]
    CC["Claude Code: claude -p stream-json (Built / Sidecar M2)"]
    CU["Cursor: agent -p stream-json (Built / ACP M2)"]
    NL["Native Loop: MyHarness-Sys1-1.7B-GRPO / Ollama / llama.cpp / MLX (Built)"]
  end

  subgraph EXT["Shared Tools, Evals & Sandbox"]
    MCP["Harness MCP Server: repo_map, search_code, cost_summary, compress_log (Built)"]
    SB["Sandbox: Worktree + macOS Seatbelt (Built) / Container (M5)"]
    EV["Harbor / Terminal-Bench Eval Wrapper (Built)"]
  end

  CLI --> RPC
  TUI -.-> RPC
  ED --> RPC
  RPC --> ENG
  ENG --> BUD
  ENG --> PRC
  ENG --> WT
  ENG --> POL
  ENG --> RTR
  ENG --> CTX
  DB --> EXP
  EV -.drives.-> CLI
  ENG -->|append + SHA-256 chain| DB
  DB --> PROJ
  ENG -->|RunSpec| AD
  AD --> CX
  AD --> CC
  AD --> CU
  AD --> NL
  CX & CC & CU & NL --> SB
  CX & CC & CU & NL -.-> MCP
```

## Live Run & Budget-Kill Lifecycle

```mermaid
sequenceDiagram
  participant U as harness CLI
  participant D as harnessd Engine
  participant W as Git Worktree
  participant A as AgentAdapter (Codex / Native)
  participant B as BudgetEnforcer
  participant S as SQLite WAL Store

  U->>D: run.start (prompt, model, max_usd, max_tokens)
  D->>W: git worktree add harness/<task>/<run>
  D->>S: append run.started (seq=1)
  D->>A: Start(ctx, RunSpec, EventSink)
  loop Streaming NDJSON events
    A->>D: NormalizeLine -> canonical Event + raw line
    alt usage event
      D->>B: Record(tokens, cost_usd, cache_savings)
      D->>S: append usage + update runs & usage_by_model
      opt cost_usd >= max_usd OR tokens >= max_tokens
        B-->>D: budget_exceeded
        D->>A: Kill() process group (SIGTERM -> SIGKILL)
      end
    else msg / tool.call / tool.result
      D->>S: append event + raw_events
    end
  end
  D->>W: Checkpoint -> refs/harness/<run>/<seq>
  D->>S: save checkpoint + append run.ended
  D-->>U: RunSummary (status, tokens, cache hit %, cost, saved)
```

## December 2026 Roadmap (Cost-First Ordering)

Each week ships a tagged milestone on `main` with unit/golden tests and updated diagrams here.

| Week | Milestone | Focus & Cost-Reduction Lever | Deliverables |
| --- | --- | --- | --- |
| **Week 1** (Dec 1–7) | **M1: Multi-Backend + CI** | Compare real USD/token cost across vendors on the same task | Claude Code (`claude -p --output-format stream-json`) & Cursor (`agent -p`) thin adapters, golden fixtures, `harness diff <runA> <runB>`, GitHub Actions CI (`go test ./...`) |
| **Week 2** (Dec 8–14) | **M3a: Native Local-Model Loop** | **Zero-USD execution** on Apple Silicon + **~50% fewer tokens** via observation masking | `internal/adapter/native` (OpenAI-compatible client for Ollama / `llama-server` / `mlx_lm.server`), minimal typed ACI (`view`, `search`, `edit`, `run` via `/usr/bin/sandbox-exec`), deterministic old-tool-output masking, append-only cache-friendly prompt log |
| **Week 3** (Dec 15–21) | **M2: Context, MCP & Editor ACP** | Cut redundant file reads via repo map; attach Zed/JetBrains without rebuilding an IDE | Policy engine, Harness MCP server (`search_code`, `find_symbol`, `memory`, `spawn_subagent`), tree-sitter repo map cached by git tree hash, minimal `harness acp` agent |
| **Week 4** (Dec 22–31) | **M4/M5: Cost Router & Evals** | Automatically pick cheapest backend that passes; escalate only on failure | Private regression suite (15–30 real repo tasks), task classifier + fallback chain (`local $0` → `mini` → `frontier` with structured handoff summary), ablation report (`pass@1` vs `USD` vs `cache hit %`) |
