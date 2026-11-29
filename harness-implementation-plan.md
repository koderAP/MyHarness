# Harness v1: implementation plan

One Go or Rust control plane that runs Claude Code, Codex CLI, Cursor's agent and local models behind a common adapter, on an append-only event log, with sandboxing, routing, evals, and editor attachment over ACP. Draft v1, 29 Nov 2026.

Source page: [Harness v1: implementation plan](https://cursor.com/canvas/store-935b95f5-594e-413d-8215-f53b82b31741/10d8b81b-31a4-4a42-9629-f4441957154b)

## Contents

- [Goals and non-goals](#goals-and-non-goals)
- [Architecture](#architecture)
  - [Event store and run model](#event-store-and-run-model)
- [Agent adapter interface](#agent-adapter-interface)
  - [Per-backend adapter notes](#per-backend-adapter-notes)
  - [TypeScript sidecar](#typescript-sidecar)
- [Native loop for local models](#native-loop-for-local-models)
- [Context and memory](#context-and-memory)
- [Tools and MCP](#tools-and-mcp)
- [Editor and IDE integration](#editor-and-ide-integration)
- [Sandboxing and approvals](#sandboxing-and-approvals)
- [Routing](#routing)
- [Evals](#evals)
- [Observability](#observability)
- [Security](#security)
- [Open source and licensing](#open-source-and-licensing)
- [Roadmap M0 to M5](#roadmap-m0-to-m5)
- [Decisions](#decisions)
  - [Rust vs Go](#rust-vs-go)
- [Tech stack](#tech-stack)
- [Sources](#sources)

> **Two facts that changed the plan.** `codex mcp-server` has been removed (use `codex app-server`, which is experimental), and OpenAI stopped reporting SWE-bench Verified in Feb 2026 over contamination and flawed tests. So the Codex deep adapter targets app-server, and the primary eval set is SWE-bench Pro V2 plus Terminal-Bench 2.0, with Verified kept only as a smoke subset.

> **Decisions now in the plan.** The control plane is Rust or Go, with Go recommended for v1. The assumed dev machine is a macOS Apple Silicon laptop. The license recommendation is Apache-2.0, aimed at an eventual open-source release. Integrate with editors over ACP; do not build an IDE.

## Goals and non-goals

### Goals

- One task API over four backends, with outputs, diffs and costs normalized into one event schema
- Every run is durable and replayable from an append-only log; crash-safe resume
- Each run gets its own git worktree by default; risky runs go in a container with egress policy
- Routing by task class, budget and latency, with fallback and best-of-n plus verifiers
- A native agent loop for local models that is good enough on small repo tasks
- Built-in eval harness: ablate harness features, not just models
- Attach existing editors over ACP; keep a CLI/TUI as the primary UX

### Non-goals (v1)

- Re-implementing Claude Code / Codex / Cursor internals; we drive them, not clone them
- Building an IDE or a full VS Code/Cursor fork; editors attach, they are not rewritten
- Multi-user / hosted service; single-user laptop plus optional remote GPU box
- Training or fine-tuning models (keep rollouts exportable for later)
- Bit-exact replay of remote model outputs (impossible); replay is of recorded events

## Architecture

```mermaid
flowchart TD
  UI[CLI / TUI / editors over ACP] --> CP[Control plane: Go or Rust]
  CP -->|append| ES[(Event store: SQLite WAL)]
  CP --> CTX[Context service]
  CP --> POL[Policy engine]
  CP -->|RunSpec| AD[Adapter layer]
  AD -->|thin| CC[Claude Code: claude -p]
  AD -.->|deep| SC[TS sidecar: Agent SDK]
  SC --> CC
  AD --> CX[Codex: app-server / exec --json]
  AD --> CU[Cursor: agent acp / agent -p]
  AD --> NL[Native loop: Ollama, llama.cpp Metal, MLX-LM]
  CC & CX & CU & NL -.-> MCP[Harness MCP server]
  CP -.-> ACP[Harness ACP agent for editors]
  CC & CX & CU & NL --> SB[Sandbox: worktree / Seatbelt / container]
  EV[Eval runner] -.drives.-> CP
```

The control plane is a single long-lived daemon (`harnessd`) written in Go or Rust. It owns the event store and the worktrees; agents are child processes or HTTP sessions it supervises. Every backend reaches harness capabilities through one MCP server the harness exposes. Editors attach by speaking ACP to the same daemon, or by using the CLI. A TypeScript sidecar is used only when a vendor SDK exists solely in TS or Python.

### Event store and run model

Model it as event sourcing, with three entities: Task (user intent), Run (one attempt by one backend in one sandbox), Step (one model turn or tool call). A best-of-n Task has n Runs; a sub-agent is a child Run with `parent_run_id`. Keep SQLite as the default store in both languages: you want SQL projections and FTS5 for retrieval. In Go use `modernc.org/sqlite` (pure Go, no CGO, easy macOS/Linux binaries) or `crawshaw.io/sqlite`; in Rust use `rusqlite`. KV alternatives (`redb` in Rust; `bbolt` or `pebble` in Go) are fine for a raw log but you would reimplement secondary indexes that SQLite already gives you.

```sql
-- one SQLite file per workspace, WAL mode, synchronous=NORMAL
CREATE TABLE events (
  run_id      TEXT NOT NULL,
  seq         INTEGER NOT NULL,          -- per-run monotonic; optimistic concurrency
  ts_ns       INTEGER NOT NULL,
  kind        TEXT NOT NULL,             -- run.started | msg.delta | msg.final | tool.call | tool.result
                                         -- | approval.req | approval.res | usage | checkpoint | run.ended
  causation   TEXT,                      -- event id this reacts to (tool.result -> tool.call)
  backend_ref TEXT,                      -- native id: claude session_id, codex item id, ACP toolCallId
  payload     BLOB NOT NULL,             -- canonical JSON; raw backend line kept in raw_events
  PRIMARY KEY (run_id, seq)
) WITHOUT ROWID;
CREATE TABLE raw_events (run_id TEXT, seq INTEGER, line BLOB, PRIMARY KEY (run_id, seq));
CREATE TABLE checkpoints (
  run_id TEXT, seq INTEGER,              -- log position the snapshot is consistent with
  git_sha TEXT,                          -- commit of the worktree (refs/harness/<run>/<seq>)
  backend_session TEXT,                  -- resume handle: session_id / threadId / ACP sessionId
  projection BLOB,                       -- materialized run state (messages, todo, budget)
  PRIMARY KEY (run_id, seq)
);
-- projections (rebuildable): runs, tool_calls, usage_by_model, files_touched
```

- Writer discipline: one writer task per run appends; readers tail by (run_id, seq > k). A unique (run_id, seq) gives you a cheap compare-and-set.
- Keep the raw backend line next to the normalized event, so a normalizer bug is fixed by re-projecting raw_events and never needs a re-run.
- Checkpoint = git commit of the worktree on a hidden ref + backend resume handle + projection snapshot at seq k. Restore = reset the worktree, then resume the backend session or replay from k.
- Replay has three modes: (a) re-project (pure, deterministic), (b) cassette re-execution where recorded tool results are served back so the harness logic is tested with no model calls, (c) fork, which branches a new Run from checkpoint k with a different backend or prompt (maps to Codex `thread/fork`).
- Idempotency: each side-effecting tool call has key hash(run_id, step, args); on crash recovery, a tool.call without a tool.result is re-checked against the worktree state before it is retried.
- Retention: deltas compact into msg.final after a run ends (like log compaction); raw_events zstd-compressed and archived per run.

## Agent adapter interface

The sketch below is language-agnostic; the Go or Rust types follow this shape. Adapters live behind a stable interface so a contributor can add a backend without forking the daemon. Built-in adapters are in-process. Third-party or experimental adapters (and the TS sidecar) are out-of-process and speak the same JSON-RPC-over-stdio run protocol. Do not use Go plugins: the plugin ABI is weak on macOS.

```ts
// language-agnostic sketch of the in-process surface
interface AgentAdapter {
  id: "claude" | "codex" | "cursor" | "native" | string;
  capabilities(): Caps;                 // streaming input, interrupt, fork, schema output, usage, subagents
  start(spec: RunSpec, sink: EventSink, signal: AbortSignal): Promise<RunHandle>;
}
interface RunHandle {
  send(msg: UserTurn): Promise<void>;   // steer mid-run if caps.streamingInput, else queue for next turn
  interrupt(): Promise<void>;           // soft: sidecar interrupt / turn/interrupt / session/cancel
  kill(): Promise<void>;                // hard: SIGTERM -> SIGKILL process group
  resumeHandle(): string | undefined;   // session_id / threadId / ACP sessionId
  done: Promise<RunOutcome>;            // {status, finalText, structured?, diffRef, usage, costUsd?}
}
interface RunSpec {
  taskId: string; runId: string; parentRunId?: string;
  workdir: string;                      // worktree path, owned by the harness
  prompt: string; systemAppend?: string;
  model?: string; budget: { usd?: number; tokens?: number; wallMs: number };
  permissions: PermissionProfile;       // read-only | edit-workspace | edit+exec | full (container only)
  mcpServers: McpServerSpec[];          // always includes the harness MCP server
  outputSchema?: JSONSchema;            // -> --json-schema / --output-schema / native constrained decoding
  env: Record<string,string>;           // secrets injected per run, never inherited, never in the repo
}
```

Each adapter is a normalizer from backend events to the canonical kinds above, plus a permission bridge that turns backend approval requests into approval.req events answered by the policy engine. Start with the thin CLI path for each backend (M1), then add the deep path where it buys interrupt, steering or approvals (M2). The Claude deep path is the sidecar; Codex app-server and Cursor ACP are spoken from the core.

### Per-backend adapter notes

The Page switches these notes with a control. All four backends are included below.

#### Claude Code

- **Spawn (thin):** `claude -p <prompt> --output-format stream-json --verbose` (add `--include-partial-messages` for token deltas). `--bare` skips CLAUDE.md, hooks, skills, plugins and project MCP for reproducible runs; it requires `ANTHROPIC_API_KEY` (no subscription OAuth). This is also Anthropic's documented path for languages other than TypeScript and Python.
- **Spawn (deep):** Claude Agent SDK is official in TypeScript and Python only (`query({ prompt, options })`). There is no official Rust or Go SDK. Deep features (`interrupt()`, streaming input, `canUseTool`, programmatic subagents, hooks) go through a TypeScript sidecar; see that section.
- **Event stream:** NDJSON: first event `system/init` (model, tools, `mcp_servers`, `mcp_server_errors`), then assistant/user messages, `system/api_retry`, `permission_denied`, terminal `result` with `session_id`, `permission_denials`, `structured_output`.
- **Context injection:** `--append-system-prompt` / `--system-prompt`, `--mcp-config` for harness tools, `--add-dir`, CLAUDE.md in the worktree (non-bare), `--json-schema` for typed final output. SDK (sidecar): `agents` option defines subagents programmatically.
- **Permissions:** `--allowedTools`, `--permission-mode` (`acceptEdits`, `auto`, `dontAsk`), `--permission-prompts none` for unattended runs, `--permission-prompt-tool` to route approvals to a harness MCP tool. Sidecar: `canUseTool` + `PreToolUse` hooks; deny rules win over hook allow.
- **Cost / tokens:** `total_cost_usd` plus per-model breakdown in `json`/`result` (client-side estimate; cumulative across `--resume`, so diff successive totals). `--max-budget-usd` caps a run.
- **Cancel / resume:** SIGINT the CLI process (exit non-zero), or sidecar `interrupt()`. Resume with `--resume <session_id>` or a `.jsonl` transcript path; `--continue` for latest.
- **Hooks as telemetry:** `PreToolUse`, `PostToolUse`, `PostToolBatch`, `SubagentStart/Stop`, `PreCompact`, `Stop` can be HTTP hooks that POST straight into the harness event log, including from a thin CLI run with no sidecar.

#### Codex CLI

- **Spawn (thin):** `codex exec --json <prompt>`; stdout becomes JSONL. Prompt from stdin with `codex exec -`. `--ephemeral` skips persisting rollout files. Must run inside a git repo unless `--skip-git-repo-check`.
- **Spawn (deep):** `codex app-server` (JSON-RPC 2.0 over stdio JSONL by default): `initialize` → `thread/start` → `turn/start`; also `turn/steer`, `turn/interrupt`, `thread/fork`, `thread/compact/start`, `thread/resume`. Docs call it experimental and not supported for production. Speak this protocol from the Go/Rust core; no TS sidecar needed.
- **Not available:** `codex mcp-server` (the `codex` / `codex-reply` MCP tools) has been removed; older blog posts still describe it. Do not build on it.
- **Event stream:** exec: `thread.started`, `turn.started`, `item.started/completed` (agent_message, reasoning, command_execution, file_change, mcp_tool_call, web_search, plan updates), `turn.completed`, `turn.failed`, `error`. app-server: `item/*`, `turn/completed` (status completed | interrupted | failed), `thread/tokenUsage/updated`.
- **Context injection:** AGENTS.md in the worktree, stdin piped as extra context, `--output-schema` for typed final output, `-o` writes final message to a file. Project MCP servers load only for trusted projects (`--trust`).
- **Permissions:** `--sandbox read-only` (exec default) | `workspace-write` | `danger-full-access`. `--full-auto` is gone; `--approve-for-me` routes approvals to automatic review. On macOS, Codex enforces this with Seatbelt via the pinned path `/usr/bin/sandbox-exec`. app-server sends `item/commandExecution/requestApproval` and related requests the harness answers.
- **Cost / tokens:** `turn.completed.usage`: `input_tokens`, `cached_input_tokens`, `output_tokens`, `reasoning_output_tokens`. No USD field: price it in the harness from a versioned price table.
- **Cancel / resume:** exec: kill the process; `codex exec resume <SESSION_ID>` or `--last`. app-server: `turn/interrupt` → turn ends `interrupted`. Auth: scope `CODEX_API_KEY` to the single invocation.

#### Cursor agent

- **Spawn (thin):** Binary is now `agent` (formerly `cursor-agent`): `agent -p --output-format stream-json [--stream-partial-output] <prompt>`. `CURSOR_API_KEY` or `--api-key` for scripts.
- **Spawn (deep):** `agent acp`: Cursor CLI runs as an ACP *agent* over stdio. The harness is then an ACP *client*. This is the opposite role from exposing the harness itself as an ACP agent to Zed or JetBrains. `initialize` → `authenticate` (`cursor_login`) → `session/new` | `session/load` → `session/prompt`; stream `session/update`; answer `session/request_permission`; `session/cancel`. Modes: agent, plan, ask.
- **Event stream:** stream-json: `system/init` (cwd, session_id, model, permissionMode), `user`, `assistant` (one per message; with partials, de-dup via `timestamp_ms`/`model_call_id`), `tool_call` started/completed with `call_id`, terminal `result`. Thinking is suppressed in print mode. On failure the stream may end with no `result`: treat EOF + non-zero exit as failed.
- **Context injection:** Prompt text and file paths (agent reads them), project rules, `.cursor/mcp.json` (project or user level; dashboard team MCP is not supported in ACP mode).
- **Permissions:** Print mode edits workspace files without `--force`; anything else needing approval is rejected. `--force`/`--yolo` runs all except `permissions.deny`. ACP permission replies: `allow-once`, `allow-always`, `reject-once`; unanswered requests block.
- **Cost / tokens:** Documented output has `duration_ms` but no token or cost fields. Record duration and model, mark cost as unknown, reconcile later from the Cursor dashboard (unverified whether ACP exposes usage).
- **Cancel / resume:** ACP `session/cancel` and `session/load`. In print mode, kill the process. A print-mode resume flag exists in the CLI help but I did not verify it: check `agent --help`.
- **Extensions:** ACP extension methods: blocking `cursor/ask_question`, `cursor/create_plan`; notifications `cursor/update_todos`, `cursor/task` (subagent done), `cursor/generate_image`.

#### Local models

- **Spawn:** The harness owns the loop. Each runtime is a long-lived server reached through an OpenAI-compatible `/v1/chat/completions`; the native loop is the only adapter that executes tools itself. Primary on the assumed Apple Silicon Mac: Ollama, llama.cpp (Metal), MLX-LM. vLLM is optional and remote (Linux/NVIDIA box), not a laptop default.
- **Ollama:** Primary. `/api/chat` with `tools` (native), plus OpenAI-compatible `/v1/chat/completions` and `/v1/responses`. Supports streamed tool calls and `think`.
- **llama.cpp:** Primary, Metal on Apple Silicon. `llama-server --jinja` enables OpenAI-style tool calls. Native parsers for Qwen 2.5 / Hermes / Llama 3.x / Mistral Nemo / GPT-OSS (Harmony) and others; a generic fallback costs more tokens. Parallel calls are opt-in via `parallel_tool_calls: true`.
- **MLX-LM:** Primary on Apple Silicon. `mlx_lm.server`, default port 8080, `/v1/chat/completions` and `/v1/models`. The docs mention tool calls in output, but I did not verify tool-calling quality per model, so treat that as unverified. A quantized KV cache disables batching.
- **vLLM:** Optional / remote only. `--enable-auto-tool-choice --tool-call-parser <name>` is required for tool calls. `tool_choice`: auto, required (≥0.8.3), none, named function (via structured outputs; the first call compiles an FSM, so latency spikes). Linux/NVIDIA; point the native loop at a remote OpenAI-compatible base URL when you have a GPU box.
- **Cost / tokens:** `usage` in responses where provided. Price local runs as wall-clock plus energy proxy (0 USD); track tokens/s and TTFT per model and quantization.
- **Cancel:** Abort the HTTP stream; the loop checks a cancellation token between steps and tool calls.

| Capability | Claude | Codex | Cursor | Native |
| --- | --- | --- | --- | --- |
| Streaming events | yes | yes | yes | yes |
| Mid-run steer | sidecar | app-server | ACP prompt | yes |
| Soft interrupt | sidecar | app-server | ACP | yes |
| Typed final output | yes | yes | no | grammar |
| Token usage | yes | yes | no | yes |
| USD cost | estimate | derive | no | 0 |
| Approval callback | yes | app-server | ACP | yes |
| Fork session | unverified | app-server | no | yes |

### TypeScript sidecar

The Claude Agent SDK is official in TypeScript and Python only. Anthropic's documented path for any other language is to run `claude -p` and parse the JSON stream, which is the M1 thin adapter. Deep features stay out of the Go/Rust core: `interrupt()`, mid-run streaming prompts, `canUseTool`, programmatic `agents`, and in-process hooks. Those require the SDK, and the SDK releases quickly, pulls a Node runtime, and bundles a Claude Code binary.

- **Process boundary:** A small Node package, `harness-claude-sidecar`, is spawned per deep Claude run. The only wire format is JSON-RPC 2.0 over stdio (NDJSON), the same envelope as out-of-process adapters.
- **What crosses it:** Inbound: RunSpec (prompt, workdir, model, budget, permission profile, MCP server list, output schema, env). Mid-run: send (steer), interrupt, kill. Outbound: canonical events (msg.delta, tool.call, tool.result, approval.req, usage, run.ended) plus the raw Claude line when useful. Approval decisions flow back as approval.res. The sidecar never writes the event store or talks to the sandbox manager directly.
- **Why it stays out of core:** Keeps the daemon free of a Node runtime and npm lockstep; isolates SDK churn and crashes; matches Anthropic's own subprocess advice; lets the sidecar be versioned and tested against a pinned Agent SDK independently of harnessd.
- **Same pattern later:** Any future TS-only vendor SDK uses this boundary. Codex app-server and Cursor ACP are already language-agnostic JSON-RPC and do not go through the sidecar.

## Native loop for local models

This is where your own harness design matters most, since you control every token. Target a mini-SWE-agent-style loop first and add structure only when ablations justify it. Tune first on Ollama, llama.cpp with Metal, and MLX-LM on the Apple Silicon machine. Treat vLLM as a remote OpenAI-compatible endpoint when a Linux GPU box is available.

1. **Small, typed tool set (ACI).** `view(path, start, end)` with line numbers and a 100-line window, `search(regex, glob)` returning file:line hits capped at 50, `edit(path, old, new)` with exact-match plus uniqueness check, `run(cmd, timeout)` with tail-truncated output, `submit()`. Fewer tools beats many for 7B–32B models. Wrap `run` in Seatbelt on macOS.
2. **Guardrails in the tool layer, not the prompt.** Lint/parse after every edit and reject edits that break syntax (SWE-agent's finding). Return structured errors the model can act on: no match, 3 matches at lines …
3. **Two tool-call encodings.** Native `tools` when the server parses them reliably (Ollama, llama-server `--jinja`, vLLM with a parser); fallback to a text protocol (one fenced action block per turn) with grammar/JSON-schema constrained decoding where available. Pick per model from the eval matrix. MLX-LM tool calling is unverified per model.
4. **Context budget.** Hard cap at 50–60% of the model's context; observation truncation with head and tail; rolling summary of older turns; repo map injected once at the top.
5. **Termination and recovery.** Step cap, repeated-action detector (same tool+args 3x → inject a hint or abort), and escalation: hand the transcript summary to a frontier backend as a child Run.

## Context and memory

- **Repo map:** tree-sitter tags → symbol graph → PageRank-ranked map within a token budget (Aider's approach). Cache it keyed by git tree hash; update incrementally on file.changed events. Use the official tree-sitter crate or go-tree-sitter bindings.
- **Retrieval:** Hybrid: ripgrep + BM25 (SQLite FTS5) first, embeddings optional (sqlite-vec) for docs and issues. Expose as the MCP tools `search_code` and `find_symbol`, so every backend gets them.
- **Compaction:** For the CLI backends, let them compact natively and log `PreCompact`/`thread/compact/start` events. For the native loop, compaction is yours: summarize-and-restart at a threshold, keeping the task, plan, files touched and open errors verbatim.
- **Sub-agent isolation:** A child Run gets a fresh context: task brief + relevant file list + read-only or scoped-write worktree. It returns a bounded report (schema-typed), never its transcript. Parent context cost stays O(report).
- **Persistent memory:** Per-repo memory table (facts, conventions, gotchas) with provenance (run_id, seq) and decay. Written only via an explicit `remember` tool or a post-run reflection step; surfaced into CLAUDE.md / AGENTS.md / rules files generated per worktree.
- **Cross-backend handoff:** Handoff = structured summary + diff + open todos, never raw transcripts, since formats differ and that is the portable state.

## Tools and MCP

- The harness ships one MCP server (stdio for local children, Streamable HTTP for containers) with: memory, search_code, find_symbol, run_tests, verify_patch, ask_human, spawn_subagent.
- Inject it per run: Claude `--mcp-config` (check `mcp_server_errors` in `system/init` and fail fast); Codex config with `required = true` so exec exits if it fails to start; Cursor `.cursor/mcp.json` written into the worktree.
- Current MCP spec version is 2026-07-28. Implement against the official SDK for the control-plane language: Go is `github.com/modelcontextprotocol/go-sdk` (official, maintained with Google); Rust is the `rmcp` crate from `modelcontextprotocol/rust-sdk` (official, implements 2026-07-28). Pin the protocol version. Do not take a TypeScript MCP SDK into the daemon.
- Treat tool descriptions and annotations from third-party servers as untrusted (the spec says so); allowlist servers per profile.
- The same daemon also exposes an ACP *agent* so editors can drive it. That is a different role from the Cursor adapter, where the harness is an ACP *client* talking to `agent acp`.

## Editor and IDE integration

Integrate with existing editors. Do not build an IDE, a VS Code fork, or a from-scratch graphical editor. The primary UX is the CLI (and a later TUI). Editors attach over ACP; MCP is a secondary hook for hosts that already speak it; a thin VS Code or Cursor extension is a fallback, not the default path.

| Editor | ACP support | How you attach |
| --- | --- | --- |
| Zed | Native ACP client | Agent Panel / External Agents, ACP Registry, or `agent_servers` in settings.json. First-class target. |
| JetBrains | Official in AI Assistant, 2025.3+ | Registry, or custom `~/.jetbrains/acp.json`. No JetBrains AI subscription required for ACP agents. Docs currently say WSL is unsupported. |
| Neovim | Community plugins, not core | CodeCompanion, avante.nvim, hermes.nvim, agentic.nvim, all listed on the official ACP clients page. Document configs; do not maintain a plugin in v1. |
| Emacs | Community package, not core | agent-shell plus acp.el, on MELPA, listed officially. Same policy: document, don't ship a package in v1. |
| VS Code | No first-party ACP in core | Marketplace / Open VSX extensions (ACP Client, ACP Patchbay, ACP Pro, and others on the official clients list). Prefer one of these over writing an extension. |
| Cursor / Windsurf / Trae | Via the same class of extensions | The official clients page lists VS Code-compatible IDEs under those extensions. Cursor's own `agent acp` is an ACP *agent*, not a first-party ACP *client* in the editor. A thin custom extension is the fallback if marketplace clients fall short. |

- **Harness as an ACP agent (primary editor path):** `harness acp` or a stdio mode on `harnessd` implements the agent role: `initialize`, `session/new`, `session/prompt`, streamed `session/update`, `session/request_permission`, `session/cancel`, then `session/load` and plans/modes. Zed and JetBrains point a custom agent command at that binary. This is M2 for the minimal surface, M3 for richer editor UX (diffs, plans, session resume).
- **Thin VS Code or Cursor extension (optional):** Only if a marketplace ACP client is not good enough (approvals, diffs, or Cursor-specific gaps). It talks to the already-running daemon over the same local JSON-RPC the CLI uses. It is a client of `harnessd`, not a second control plane, and it must not grow into an editor.
- **Harness as an MCP server:** Already in the plan. Useful inside any MCP host (including the editors above) for memory, search, and `spawn_subagent`. MCP is not a substitute for ACP: it has no standard session/prompt/diff/permission UX for a coding agent.
- **CLI and TUI as the primary UX:** Day-to-day use, scripting, CI, and evals go through `harness`. A TUI (bubbletea in Go, or ratatui in Rust) comes after the CLI is solid. This is also how you dogfood the event log and approvals without an editor.
- **Optional web dashboard:** A read-only viewer over the event store (timelines, diffs, cost). Ship it in M4 with observability, not as a product UI and not as a place to edit code.

## Sandboxing and approvals

The assumed daily machine is macOS on Apple Silicon. Design the default path for Seatbelt and a Linux-VM container runtime on the Mac; treat Linux Landlock, seccomp and namespaces as the CI and eval-host path, not the laptop default. Current Claude Code and Codex Linux implementations document bubblewrap, not Landlock; use Landlock and seccomp if you implement your own Linux sandbox.

| Tier | Isolation | Network | Use for |
| --- | --- | --- | --- |
| T0 read | worktree, backend read-only mode | model API only | Q&A, review, planning |
| T1 edit | worktree + backend sandbox; native-loop `run` wrapped in Seatbelt (`/usr/bin/sandbox-exec`) | model API + package mirror | default coding runs on the Mac |
| T2 exec | Linux container via Docker Desktop, OrbStack, Colima, or Apple `container`; worktree bind-mounted | egress proxy allowlist | tests, builds, untrusted repos |
| T3 full | container or VM, dangerous flags allowed | explicit per-run allowlist | evals, best-of-n fan-out, Harbor tasks |

- `git worktree add` per Run on branch `harness/<task>/<run>`; the harness commits checkpoints, the agent never pushes. Merge = human-approved cherry-pick or PR.
- macOS Seatbelt: both Claude Code and Codex document Seatbelt as the macOS sandbox. Codex pins `/usr/bin/sandbox-exec` (not a PATH lookup) and generates an SBPL profile; copy that discipline. Claude Code builds on `@anthropic-ai/sandbox-runtime`. Generate a deny-default profile with writable roots and, when needed, a network proxy exception.
- Containers on the Mac are Linux VMs, so Harbor and SWE-bench Pro images run. Docker Desktop, OrbStack and Colima all work. Apple's `container` tool (https://github.com/apple/container) is Apple Silicon only and is supported on macOS 26 or later; treat it as an optional runtime, detected at start, not a hard requirement.
- Linux (CI, remote eval host): bubblewrap where you are wrapping vendor agents the way they already do, or Landlock plus seccomp plus user namespaces for the native loop. Rust crates to evaluate: `landlock`, `nix`, `birdcage`. Go: `golang.org/x/sys/unix`. gVisor is itself Go, but it is a userspace kernel, far too heavy for laptop T1.
- Network policy via an HTTP(S) CONNECT proxy in the container network with a domain allowlist (model endpoints, registry mirror); log every connection as an event.
- Approvals: policy engine answers backend approval requests automatically from rules (path globs, command prefixes); anything else becomes an approval.req surfaced in the TUI or the ACP client's permission prompt, with a timeout → deny.
- Note `claude -p` without `--bare` runs project hooks and `.mcp.json` from untrusted folders with no trust dialog; for foreign repos use `--bare` or T2.

## Routing

1. **Classify.** Cheap local classifier (small model + features: diff size estimate, files mentioned, test presence, language) → class: question, small-edit, multi-file feature, debug-with-repro, refactor, long-horizon.
2. **Score.** For each (backend, model): expected success p from your eval history per class, expected cost and latency. Choose argmax of p − λ·cost − μ·latency under the task budget. Start with a hand-written table and learn λ, μ later.
3. **Fallback.** On failure, budget overrun or rate-limit, escalate: local → cheaper frontier → strongest, carrying the handoff summary. Rate-limit and auth errors fail over immediately without counting as task failure.
4. **Best-of-n.** Fan out n Runs (mixed backends) in parallel worktrees; verifier ladder: build passes → existing tests → generated repro test → LLM judge on diff vs. task. Pick top; log all for routing data.

## Evals

- **SWE-bench Pro V2 (primary):** 642 tasks across 11 repos, Harbor task dirs with public images; a HARD-51 subset. Follow its locked protocol: offline agent phase, re-grade the captured diff on a pristine image, 50-minute budget. These run in Linux containers (T3), including on the Mac via Docker Desktop, OrbStack, Colima or Apple `container`.
- **Terminal-Bench 2.0:** `harbor run --dataset terminal-bench@2.0 --agent <agent> --model <model>`. Write a Harbor agent (subclass `BaseInstalledAgent`) that wraps your harness, so the same harness is scored as built-in agents like claude-code are. Harbor itself stays Python; it is an eval driver, not the control plane.
- **SWE-bench Verified / Lite:** Fixed 50-task smoke subset only, via sb-cli or Harbor. Do not treat score deltas as capability signal (contamination, flawed tests per OpenAI, Feb 2026).
- **Own regression suite:** 30–60 tasks mined from your own repos (DB/systems code): a commit's parent + issue text + hidden tests. Uncontaminated by construction; this is the suite that gates merges to the harness.
- **Harness ablations:** Same model, toggle one feature: repo map on/off, lint-on-edit, compaction strategy, subagents, memory, best-of-n with n ∈ {1,3,5}, verifier ladder depth. Report pass@1, cost, wall time, with bootstrap CIs.

Budget reality: a full SWE-bench Pro run on frontier models is expensive. Run ablations on a stratified 60–100 task sample with 3 seeds, and full sets only at milestone gates.

## Observability

- The event store is the trace. Export to OpenTelemetry spans (run → step → tool) using the GenAI semantic conventions, so Jaeger/Phoenix/Langfuse can view it.
- Per-run dashboards from projections: tokens and USD by model, cache hit rate (Codex `cached_input_tokens`), tool error rate, steps to completion, approvals waited.
- `harness trace <run>` TUI: timeline of steps with diffs at each checkpoint; `harness diff <runA> <runB>` for ablation forensics. The optional web dashboard is a read-only view of the same projections.
- Structured stderr capture per child; alert on stream ending without a terminal result (Cursor documents that this can happen).

## Security

- Secrets broker: API keys live in the macOS Keychain; injected into the single child env that needs them (Codex docs explicitly warn against job-level key env vars). Never in containers that run repo code; use a model-API proxy so the sandbox sees no key. Never commit secrets, `.env` files, or subscription credentials.
- Prompt injection: repo files, issues and web content are untrusted. Tier gating means injected text can at worst edit the worktree; egress allowlist blocks exfiltration.
- Hooks and MCP from cloned repos execute code: default to `--bare` (Claude), untrusted project (Codex), and generated `.cursor/mcp.json` for foreign repos.
- Audit: approvals and policy decisions are events; the log is append-only and hash-chained (prev_hash in payload) so tampering is detectable.
- Vendor terms: automating subscription-login CLIs (Claude Code OAuth, ChatGPT/Codex subscription, Cursor login) may be restricted. The supported automation path is API keys (`ANTHROPIC_API_KEY`, `CODEX_API_KEY`, `CURSOR_API_KEY`). Users and contributors are responsible for their own ToS compliance; the project docs should say so explicitly.

## Open source and licensing

Plan the repo as if it will be public. Recommend Apache-2.0, not MIT and not a dual license in v1. Apache-2.0 is what the official MCP SDKs and the official ACP Rust SDK already use, it includes an express patent grant (useful if companies later contribute adapters), and it is familiar in systems and cloud projects. MIT is shorter but has no patent grant. Add a Developer Certificate of Origin (commit sign-off) rather than a corporate CLA unless a foundation takes the project later.

- Contributor-friendly adapter boundary: a stable AgentAdapter (in-process) plus the JSON-RPC-over-stdio run protocol (out-of-process). A third-party backend can ship as a binary the daemon execs. Keep a `CONTRIBUTING.md` with the interface, event schema, and a golden-file test harness for normalizers.
- No vendor secrets in the repo: gitignore for `.env`, key files and editor auth dumps; ship `.env.example` with names only; CI uses GitHub Actions secrets, never files. Do not vendor CLAUDE.md / AGENTS.md that contain personal instructions or keys.
- No vendor binaries or ToS-encumbered prompts in the tree. Wrap CLIs the user already installed. Document which features need API keys versus a subscription login, and that subscription automation may violate a vendor's terms.
- NOTICE and LICENSE at the root; third-party attributions for bundled code. Prefer dependencies that are themselves Apache-2.0 or MIT.

## Roadmap M0 to M5

| Milestone | Deliverables | Exit criteria | Est. |
| --- | --- | --- | --- |
| M0 skeleton | Go (recommended) or Rust repo under Apache-2.0, event store, `harnessd` + CLI, worktree manager, Claude thin adapter (`claude -p` stream-json), CONTRIBUTING and the adapter interface | A run of `claude -p` lands in the log; kill -9 the daemon and `harness resume` continues; `LICENSE` and a clean tree with no secrets | 1 wk |
| M1 three backends | Codex exec + Cursor `-p` thin adapters, canonical event schema, raw_events re-projection, cost table, JSON-RPC run protocol sketch for out-of-process adapters | Same task runs on all three; diffs, usage and status are normalized; golden-file tests per normalizer | 2 wk |
| M2 control | TS sidecar for the Claude Agent SDK; Codex app-server; Cursor `agent acp` client adapter; policy engine; approvals in the CLI; harness MCP server v1; minimal harness ACP *agent* (`initialize`, session new/prompt/update/cancel/permission) so Zed and JetBrains can attach | Interrupt and steer work on the deep paths; no approval bypasses the policy engine; a Zed custom agent and a JetBrains `acp.json` entry can drive one end-to-end run | 3 wk |
| M3 local + context | Native loop on Ollama, llama.cpp Metal and MLX-LM (vLLM as a remote endpoint); Seatbelt-wrapped `run`; repo map; retrieval; compaction; sub-agent child Runs; richer ACP (session/load, plans, modes) and editor config docs for Neovim and Emacs | Native loop baseline on your own suite with a 30B-class local model (target set after that baseline); an editor other than Zed or JetBrains can attach from a documented config | 3 wk |
| M4 evals | Harbor agent wrapper, SWE-bench Pro sample, TB2, own suite, ablation runner, OTel export, read-only web dashboard over the event log | Reproducible eval report with CIs; CI gate on own suite | 2 wk |
| M5 routing | Classifier, scoring table from eval data, fallback chain, best-of-n with verifier ladder, container runtime auto-detect (Docker Desktop / OrbStack / Colima / Apple `container`) plus egress proxy | Router beats the best single backend on cost-adjusted pass@1 on held-out tasks | 3 wk |

Estimates assume part-time work alongside coursework. Each milestone ends with a tagged release and an eval snapshot in the log. A thin VS Code or Cursor extension is not on the critical path; add it after M2 only if a marketplace ACP client is insufficient.

## Decisions

1. Integration depth: thin CLI wrappers everywhere first (stable, documented) vs. going straight to deep protocols (Agent SDK sidecar, experimental Codex app-server, ACP) for interrupt, steer and approvals.
2. Canonical internal protocol: own JSON-RPC adapter interface vs. standardizing on ACP inside the daemon. Either way, ACP is the *external* editor protocol. Cursor and Codex community ACP adapters remain unverified quality.
3. Control-plane language: resolved to Rust or Go (TypeScript and Python are out of the daemon). Recommendation: Go for v1. Comparison and flip conditions are in the next subsection.
4. Default isolation: worktree + Seatbelt + each backend's own sandbox vs. always-container with an egress proxy (slower startup on a Mac VM, uniform guarantees).
5. Auth and billing: API keys (required by `claude --bare`, exact usage, the ToS-safer automation path) vs. subscription logins (cheaper, weaker accounting, possible ToS limits).
6. Local hardware: resolved, with an assumption. Daily machine is macOS on Apple Silicon. Primary local backends are Ollama, llama.cpp with Metal, and MLX-LM. vLLM is optional and remote. Revisit if the machine is Intel Mac or a Linux/NVIDIA box.
7. Primary metric: cost-adjusted pass@1 on your own suite vs. public leaderboard numbers (SWE-bench Pro, TB2).
8. Editor surface: resolved. Integrate via ACP (and MCP, CLI); do not build an IDE.

### Rust vs Go

Both are fit for a long-running supervisor that spawns agents, tails JSONL, and appends to SQLite. The workload is process control, streaming parse, and policy, not a tight inner loop. Go is the v1 recommendation because you can ship M0–M2 faster, the official MCP SDK is first-party and maintained with Google, and on macOS the important sandbox primitive is `/usr/bin/sandbox-exec`, which both languages just exec. Rust wins later if ACP becomes the spine of the project or you want in-process Linux sandboxing reused from Codex's own crates.

| Dimension | Go | Rust |
| --- | --- | --- |
| Subprocess and JSONL | `os/exec` with process groups, `bufio.Scanner`, `encoding/json`; one goroutine per stream is the natural model | tokio `Command`, `BufReader`, serde; equally solid, more ceremony |
| Cancellation | `context.Context` plumbed into exec, HTTP and SQLite; first-class and boring | `CancellationToken` / dropped `CancellationToken` / `select!`; explicit and safe, more types to thread |
| Event store | `modernc.org/sqlite` (no CGO) or `crawshaw.io/sqlite`; `bbolt` / `pebble` if you drop SQL | `rusqlite`; `redb` as a KV alternative |
| macOS sandbox | exec the pinned `/usr/bin/sandbox-exec`; `golang.org/x/sys/unix` for process groups and limits | same exec; `nix` / `rustix` for the low-level bits; Codex's open-source `seatbelt.rs` is a readable reference |
| Linux sandbox | `x/sys/unix`; gVisor is Go but is not a laptop Seatbelt replacement | Clearer in-process options: `landlock`, `birdcage`, `nix`. A reason to flip if this becomes core. |
| MCP | Official SDK: `github.com/modelcontextprotocol/go-sdk` (maintained with Google), client and server, 2026-07-28 | Official SDK: `rmcp` from `modelcontextprotocol/rust-sdk`, also 2026-07-28 |
| ACP | No official SDK | Official `agent-client-protocol` crate (Client, Agent, Proxy, Conductor). Community Go libraries exist (coder/acp-go-sdk and others on the ACP community page). |
| macOS dev velocity | Single static binary, trivial cross-compile, no CGO if you stay on modernc; plugins are a poor fit, so out-of-process adapters anyway | Excellent once the crate graph settles; slower iterate-compile on a large daemon; official ACP and Codex-adjacent crates pay off later |

Flip to Rust if any of these become true: you standardize internally on ACP and want the official SDK plus conductor/proxy/rmcp integration; you need in-process Landlock or seccomp rather than wrapping `sandbox-exec` and containers; you want to reuse Codex's open-source Rust sandboxing directly; or the community Go ACP libraries lag the protocol badly. A preference for Rust alone is not a weak reason, but it is not required by this workload on a Mac.

## Tech stack

- **Control plane:** Go 1.23+ recommended (one `harnessd` binary, `os/exec` process groups, `context.Context`). Rust + tokio is the alternative. Not TypeScript or Python in the daemon.
- **Sidecar:** Node 22+ package `harness-claude-sidecar` using `@anthropic-ai/claude-agent-sdk`, JSON-RPC over stdio, only for deep Claude runs
- **Storage:** SQLite WAL + FTS5 via `modernc.org/sqlite` or `rusqlite`; sqlite-vec optional; Litestream for backup
- **Protocols:** MCP: official `go-sdk` or `rmcp`. ACP: official `agent-client-protocol` crate, or a community Go SDK evaluated at M2 (`github.com/coder/acp-go-sdk` is listed on the ACP community page). Codex app-server JSON-RPC from core. Claude Agent SDK only in the sidecar.
- **Native loop:** OpenAI-compatible client over Ollama, llama-server (Metal), mlx_lm.server; optional remote vLLM; tree-sitter bindings for repo maps
- **Sandbox:** git worktrees; macOS Seatbelt via `/usr/bin/sandbox-exec`; containers through Docker Desktop, OrbStack, Colima or Apple `container`; Linux Landlock/seccomp or bubblewrap in CI
- **Evals:** Harbor stays Python (`uv tool install harbor`) as an external driver; SWE-bench Pro V2 tasks; sb-cli for Verified smoke runs
- **UX:** CLI first; TUI later (bubbletea or ratatui); editors over ACP; optional read-only web dashboard in M4
- **License:** Apache-2.0 with a Developer Certificate of Origin

Status as of 29 Nov 2026 (the Page checklist; items cannot be ticked in this file):

- [x] Interfaces checked against docs — 29 Nov 2026
- [x] Control plane language: Rust or Go, Go recommended for v1 — resolved
- [x] Hardware: macOS Apple Silicon assumed; Ollama, llama.cpp Metal, MLX-LM primary — resolved, assumed
- [x] License: Apache-2.0 recommended — resolved
- [x] Editor surface: integrate over ACP, do not build an IDE — resolved
- [ ] Cursor print-mode resume flag and model flag — check `agent --help`
- [ ] MLX-LM tool-calling reliability per model — unverified
- [ ] Community Go ACP SDKs vs official Rust crate, evaluated at M2 — unverified quality
- [ ] Claude Agent SDK session fork — unverified
- [ ] User's macOS version for Apple `container` (supported on macOS 26+) — detect at runtime

## Sources

1. [Run Claude Code programmatically (headless, stream-json, permissions)](https://code.claude.com/docs/en/headless) — code.claude.com
2. [Claude Agent SDK overview (Python and TypeScript only)](https://code.claude.com/docs/en/agent-sdk/overview) — code.claude.com
3. [Claude Agent SDK TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript) — code.claude.com
4. [Agent SDK subagents](https://code.claude.com/docs/en/agent-sdk/subagents) — code.claude.com
5. [Claude Code hooks reference](https://code.claude.com/docs/en/hooks) — code.claude.com
6. [Claude Code sandboxing (Seatbelt on macOS)](https://code.claude.com/docs/en/sandboxing) — code.claude.com
7. [Codex non-interactive mode (exec, --json, sandbox)](https://developers.openai.com/codex/noninteractive) — developers.openai.com
8. [Codex app-server protocol](https://developers.openai.com/codex/app-server) — developers.openai.com
9. [Codex sandboxing (Seatbelt on macOS)](https://developers.openai.com/codex/concepts/sandboxing) — developers.openai.com
10. [Codex Seatbelt implementation (pins /usr/bin/sandbox-exec)](https://github.com/openai/codex/blob/main/codex-rs/sandboxing/src/seatbelt.rs) — github.com
11. [Codex MCP server removal](https://learn.chatgpt.com/docs/mcp-server) — learn.chatgpt.com
12. [Cursor CLI headless](https://cursor.com/docs/cli/headless) — cursor.com
13. [Cursor CLI output format](https://cursor.com/docs/cli/reference/output-format) — cursor.com
14. [Cursor CLI ACP (agent role)](https://cursor.com/docs/cli/acp) — cursor.com
15. [Agent Client Protocol](https://agentclientprotocol.com/overview/introduction) — agentclientprotocol.com
16. [ACP clients (Zed, JetBrains, Neovim, Emacs, VS Code extensions)](https://agentclientprotocol.com/get-started/clients) — agentclientprotocol.com
17. [Official ACP Rust SDK](https://agentclientprotocol.com/libraries/rust) — agentclientprotocol.com
18. [agent-client-protocol crate](https://crates.io/crates/agent-client-protocol) — crates.io
19. [ACP community libraries (includes Go)](https://agentclientprotocol.com/libraries/community) — agentclientprotocol.com
20. [coder/acp-go-sdk (community)](https://github.com/coder/acp-go-sdk) — github.com
21. [Official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) — github.com
22. [Official MCP Rust SDK (rmcp)](https://github.com/modelcontextprotocol/rust-sdk) — github.com
23. [MCP specification (2026-07-28)](https://modelcontextprotocol.io/specification/latest) — modelcontextprotocol.io
24. [Zed external agents (native ACP)](https://zed.dev/docs/ai/external-agents) — zed.dev
25. [JetBrains AI Assistant ACP](https://www.jetbrains.com/help/ai-assistant/acp.html) — jetbrains.com
26. [codecompanion.nvim](https://github.com/olimorris/codecompanion.nvim) — github.com
27. [agent-shell for Emacs](https://github.com/xenodium/agent-shell) — github.com
28. [VS Code ACP Client extension (not first-party in core)](https://zed.dev/acp/editor/vscode) — zed.dev
29. [Apple container (Apple Silicon, macOS 26+)](https://github.com/apple/container) — github.com
30. [Ollama tool calling](https://docs.ollama.com/capabilities/tool-calling) — docs.ollama.com
31. [llama.cpp function calling](https://github.com/ggml-org/llama.cpp/blob/master/docs/function-calling.md) — github.com
32. [MLX-LM server](https://github.com/ml-explore/mlx-lm/blob/main/mlx_lm/SERVER.md) — github.com
33. [vLLM tool calling](https://docs.vllm.ai/en/latest/features/tool_calling.html) — docs.vllm.ai
34. [Why we no longer evaluate SWE-bench Verified](https://openai.com/index/why-we-no-longer-evaluate-swe-bench-verified/) — openai.com, 23 Feb 2026
35. [SWE-bench Pro V2](https://labs.scale.com/blog/swe-bench-pro-v2) — labs.scale.com
36. [Terminal-Bench 2.0 (Harbor)](https://github.com/harbor-framework/terminal-bench-2) — github.com
37. [Harbor framework](https://github.com/harbor-framework/harbor) — github.com
38. [sb-cli (SWE-bench)](https://github.com/swe-bench/sb-cli) — github.com
