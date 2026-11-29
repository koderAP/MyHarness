# Coding-Agent Harness Resource Vault v1

94 verified sources on harness design for coding agents, as of 29 Nov 2026: context, sub-agents, long runs, benchmarks, sandboxing, routing and local models. Every link was opened while building this page.

Source page: [Coding-Agent Harness Resource Vault v1](https://cursor.com/canvas/store-935b95f5-594e-413d-8215-f53b82b31741/0939cb93-70c9-408a-b84e-aaa2297cf0f5)

## Contents

- [What matters for your harness](#what-matters-for-your-harness)
- [Same model, different harness](#same-model-different-harness)
- [The vault](#the-vault)
  - [Context & memory](#context-memory) (12)
  - [Benchmarks](#benchmarks) (11)
  - [Harness ablations](#harness-ablations) (11)
  - [Open-source harnesses](#open-source-harnesses) (11)
  - [Harness design](#harness-design) (9)
  - [Sandboxing](#sandboxing) (7)
  - [Multi-agent](#multi-agent) (6)
  - [Evals & methodology](#evals-methodology) (5)
  - [Local models](#local-models) (5)
  - [Protocols & integration](#protocols-integration) (5)
  - [Routing & serving](#routing-serving) (5)
  - [Long-horizon](#long-horizon) (4)
  - [Models & training](#models-training) (3)
- [Coverage](#coverage)
- [Method and caveats](#method-and-caveats)

## What matters for your harness

1. Harness is a first-order variable, not a wrapper. Same-model spreads reach 44 pp (#43), 40x tokens per solved task (#41), and +13.7 pp from harness-only edits (#37). Build the eval loop first, using Harbor and Terminal-Bench with a neutral baseline harness (#63, #62, #71), and log every result as a (model, harness, budget) triple.

2. Context management: cheap deterministic steps first, LLM summaries last. Masking or eliding old tool output matches summarisation at about half the cost (#22, #40, #42). When you do summarise, keep anchored, sectioned state (files touched, decisions, next step) and test it with probes (#21, #23). Trained self-summaries (#25) show where vendor models are heading.

3. Design the prompt as an append-only, cache-friendly log. Prefix stability is the main cost and latency lever (#9, #19). With local servers, check prefix-cache reuse per API surface, since llama-server behaved differently on OpenAI- vs Anthropic-style endpoints (#83).

4. Disclose progressively: a small index up front, details on demand. AGENTS.md as a map (#10, #90), skills (#6), tool search and code-as-tools (#4, #5), and spilling large outputs to files (#26) all load less static context and lift quality.

5. Parallelise reads; serialise or lock writes. Isolated-context subagents win on breadth (#28, #34). Shared-state writers need full traces or explicit coordination: Cognition's warning (#29), Cursor's planner/worker split (#32) and Anthropic's lock files on git (#31).

6. Long-horizon state belongs outside the context window. Use progress files, feature lists, git commits, and test oracles plus a forced build-verify loop (#30, #33, #37). Agents left alone tend to re-read their code and stop.

7. Treat leaderboards as noisy. OpenAI dropped Verified (#53) and estimates about 30% of SWE-Bench Pro is broken (#54); TB 2.1 repaired 28 of 89 tasks and reordered harnesses (#61). Report confidence intervals and tokens, and keep a private task set (#50, #64).

8. Integrate through each vendor's programmatic surface and sandbox at the OS level. That means Codex App Server JSON-RPC (#11), Claude Agent SDK (#69), headless Cursor CLI (#70), and Ollama's Anthropic-compatible endpoint for local models (#82). Reuse bubblewrap/Seatbelt-style sandboxes with a network proxy (#13, #14, #15); escalate to gVisor or Firecracker for untrusted remote runs (#16, #17).

> **For your orchestrator.** The evidence favours a thin, model-specific harness profile per backend (#36, #43) over one generic loop. Tune it per model on your own evals, the way Cursor and LangChain do.

## Same model, different harness

Terminal-Bench accuracy (%) for the same models in the vendor CLI vs the neutral Terminus 2 harness, on 2.0 and on the repaired 2.1 (source: entry #61).

| Model | Harness | TB 2.0 | TB 2.1 |
| --- | --- | --- | --- |
| Opus 4.6 | Claude Code | 58.0% | 70.1% |
| Opus 4.6 | Terminus 2 | 62.9% | 63.8% |
| GPT-5.3-Codex | Codex CLI | 73.3% | 79.1% |
| GPT-5.3-Codex | Terminus 2 | 64.7% | 68.5% |
| Gemini 3.1 Pro | Gemini CLI | 61.3% | 67.1% |
| Gemini 3.1 Pro | Terminus 2 | 63.0% | 70.7% |

Claude Code trailed Terminus 2 on 2.0 and led it on 2.1 with the same model, while Gemini 3.1 Pro did better in the neutral harness on both. Harness rankings depend on task-set quality.

## The vault

Titles link to the source; # numbers match the citations above. All 94 entries are listed below, grouped by category.

### Context & memory

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 5 | [Code execution with MCP](https://www.anthropic.com/engineering/code-execution-with-mcp) | Anthropic | 2025-11-04 | Blog | Expose MCP servers as code APIs on a filesystem so the agent loads only needed definitions; their example drops 150,000 to 2,000 tokens (98.7%). |
| 6 | [Equipping agents with Agent Skills](https://www.anthropic.com/engineering/equipping-agents-for-the-real-world-with-agent-skills) | Anthropic | 2025-10-16 | Blog | Progressive disclosure: only skill name and description are preloaded; SKILL.md bodies and linked files load on demand. |
| 7 | [Effective context engineering for AI agents](https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents) | Anthropic | 2025-09-29 | Blog | Context is a finite attention budget; long horizons rely on compaction, structured note-taking outside the window, and sub-agent architectures. |
| 19 | [Context Engineering for AI Agents: Lessons from Building Manus](https://manus.im/blog/Context-Engineering-for-AI-Agents-Lessons-from-Building-Manus) | Manus (Yichao 'Peak' Ji) | 2025-07-18 | Blog | KV-cache hit rate is the key metric (about 100:1 input:output; cached tokens 10x cheaper): stable prefixes, append-only context, file system as memory, todo.md recitation. |
| 20 | [Context Rot](https://research.trychroma.com/context-rot) | Chroma Research | 2025-07-14 | Report | Across 18 models, performance degrades with input length in non-uniform ways even on simple tasks; long windows are not free capacity. |
| 21 | [Evaluating Context Compression for AI Agents](https://factory.com/news/evaluating-compression) | Factory Research | 2025-12-16 | Blog | Probe-based eval (recall, artifact, continuation, decision): anchored iterative structured summaries 3.70/5 vs Anthropic 3.44 and OpenAI 3.35; optimise tokens per task, not per request. |
| 22 | [The Complexity Trap: Simple Observation Masking Is as Efficient as LLM Summarization](https://arxiv.org/abs/2508.21433) | Lindenbauer et al. (JetBrains), arXiv 2508.21433 | 2025-08-29 | Paper | In SWE-agent on Verified, masking old observations halves cost and matches LLM summarisation; a hybrid saves a further 7% and 11%. |
| 23 | [ACON: Optimizing Context Compression for Long-horizon LLM Agents](https://arxiv.org/abs/2510.00615) | Kang et al., arXiv 2510.00615 | 2025-10-01 | Paper | Optimises compression guidelines in natural language from failure analysis, then distils the compressor; peak tokens down 26-54% with better task success. |
| 24 | [Agentic Context Engineering (ACE)](https://arxiv.org/abs/2510.04618) | Zhang et al., arXiv 2510.04618 | 2025-10-06 | Paper | Contexts as evolving playbooks with incremental generate/reflect/curate updates to avoid brevity bias and context collapse; +10.6% on agent benchmarks. |
| 25 | [Training Composer for longer horizons (self-summarization)](https://cursor.com/blog/self-summarization) | Cursor | 2026-03-17 | Blog | Compaction trained inside RL: self-summary cuts compaction error by 50% vs a tuned baseline at one-fifth the tokens while reusing the KV cache. |
| 26 | [Dynamic context discovery](https://cursor.com/blog/dynamic-context-discovery) | Cursor | 2026-01-06 | Blog | Less static context up front: long tool outputs become files, MCP tool descriptions are synced to a folder and pulled only when needed. |
| 27 | [Improving agent with semantic search](https://cursor.com/blog/semsearch) | Cursor | 2025-11-06 | Blog | Adding semantic search on top of grep raised Q&A accuracy 12.5% on average (6.5-23.5% by model) and improved code retention. |

### Benchmarks

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 53 | [Why we no longer evaluate SWE-bench Verified](https://openai.com/index/why-we-no-longer-evaluate-swe-bench-verified/) | OpenAI | 2026-02-23 | Blog | Verified is contaminated and saturated; in an audited hard subset at least 59.4% of tasks had tests rejecting correct fixes. OpenAI recommends SWE-bench Pro. |
| 54 | [Separating signal from noise in coding evaluations](https://openai.com/index/separating-signal-from-noise-coding-evaluations/) | OpenAI | 2026-07-08 | Report | Audit of SWE-Bench Pro estimates about 30% of tasks are broken; even the recommended successor needs cleaning before scores mean much. |
| 55 | [SWE-Bench Pro](https://arxiv.org/abs/2509.16941) | Deng et al. (Scale AI), arXiv 2509.16941 | 2025-09-21 | Paper | 1,865 long-horizon tasks from 41 repos in public, held-out and commercial splits to resist contamination; multi-file patches. |
| 56 | [SWE-Bench Pro leaderboard](https://scale.com/leaderboard/swe_bench_pro_public) | Scale AI | Rolling (checked 2026-11-29) | Benchmark | Public-split leaderboard; the current default headline coding number after Verified's retirement. |
| 57 | [SWE-bench Goes Live!](https://arxiv.org/abs/2505.23419) | Zhang et al. (Microsoft), arXiv 2505.23419 | 2025-05-29 | Paper | Automated curation of fresh issues: 1,319 post-2024 tasks across 93 repos, each with its own Docker image; continuously updatable. |
| 58 | [Introducing SWE-bench Verified](https://openai.com/index/introducing-swe-bench-verified/) | OpenAI | 2024-08-13 | Benchmark | 500 human-validated SWE-bench tasks; historically the standard, now retired by OpenAI (see entry 53). |
| 59 | [SWE-bench leaderboards](https://www.swebench.com) | SWE-bench team | Rolling (checked 2026-11-29) | Benchmark | Official boards incl. bash-only (mini-SWE-agent) track, the cleanest model-vs-model comparison under a fixed harness. |
| 60 | [Terminal-Bench 2.0 paper](https://arxiv.org/abs/2601.11868) | Merrill, Shaw, Carlini et al., arXiv 2601.11868 | 2026-01-17 | Paper | 89 hard terminal tasks, each with its own environment, human solution and tests; frontier agents scored under 65% at release. |
| 61 | [Terminal-Bench 2.1](https://www.tbench.ai/news/terminal-bench-2-1) | Terminal-Bench team | 2026 (approx.) | Benchmark | Fixes 28 of 89 tasks; Opus 4.6 in Claude Code rose 58.0% to 70.1% while Opus 4.6 in Terminus 2 moved 62.9% to 63.8%: broken tasks hit harnesses unequally. |
| 62 | [Terminal-Bench leaderboard](https://www.tbench.ai) | tbench.ai | Rolling (checked 2026-11-29) | Benchmark | Ranks agent-model pairs, with Terminus 2 as the neutral reference harness; compare a CLI to Terminus 2 on the same model to read harness lift. |
| 65 | [Aider LLM leaderboards](https://aider.chat/docs/leaderboards/) | Aider | Rolling (checked 2026-11-29) | Benchmark | Polyglot edit benchmark that also reports edit-format compliance, a quick probe of whether a local model can drive diff-based editing. |

### Harness ablations

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 37 | [Improving Deep Agents with harness engineering](https://www.langchain.com/blog/improving-deep-agents-with-harness-engineering) | LangChain | 2026-02-17 | Blog | Harness-only changes took gpt-5.2-codex from 52.8% to 66.5% on Terminal-Bench 2.0: forced build-verify loop, injected env context, time budgets, loop detection. |
| 39 | [Meta-Harness: End-to-End Optimization of Model Harnesses](https://arxiv.org/abs/2603.28052) | Lee, Khattab, Finn et al., arXiv 2603.28052 | 2026-03-30 | Paper | Outer-loop agent searches over harness code with filesystem access to prior candidates' source, scores and traces; discovered harnesses beat hand-built ones on Terminal-Bench 2. |
| 40 | [An Empirical Study of Harness Design for Coding Agents](https://arxiv.org/abs/2609.20804) | Fan et al., arXiv 2609.20804 | 2026-09-17 | Paper | 176 matched settings: rule-based elision before LLM summary is most efficient; recoverable elision adds nothing; planning helps weak models; bash-only is cheaper for strong ones. |
| 41 | [The Scaffold Effect in Coding Agents](https://arxiv.org/abs/2607.22585) | Vats, Golev, arXiv 2607.22585 | 2026-06-08 | Paper | Goose vs OpenCode vs OpenHands-SDK on Terminal-Bench Pro: up to 40x tokens per solved task, 0-8 pp pass-rate gaps, harness-specific failure fingerprints. |
| 42 | [Same Model, Different Harness: Different Coding-Agent Results](https://arxiv.org/abs/2608.26218) | Sydney Lewis, arXiv 2608.26218 | 2026-08-26 | Paper | Shortening older tool results plus stall detection at a 20,480-token window: mean F2P fraction 28% to 49%, complete solutions 43 to 72 on 169 Verified tasks. |
| 43 | [Pairing Matters: Lightweight Coding Agents](https://arxiv.org/abs/2610.32131) | Zhao, Poskitt, Lo, arXiv 2610.32131 | 2026-10-23 | Paper | 6 open harnesses x 3 small open models, 1,800 runs: same-model resolve rates differ by up to 44 pp, rankings flip by model, tokens per fix vary over 20x. |
| 44 | [Live-SWE-agent](https://arxiv.org/abs/2511.13646) | Xia et al., arXiv 2511.13646 | 2025-11-17 | Paper | Starts from bash-only mini-SWE-agent and evolves its own scaffold on the fly; 77.4% on SWE-bench Verified without test-time scaling. |
| 45 | [Droid: #1 on Terminal-Bench](https://factory.ai/news/terminal-bench) | Factory | 2025-09-25 | Blog | 58.75% on Terminal-Bench (v1); claims agent design, not model choice, was decisive, leading on every model tested. |
| 46 | [Raising the bar on SWE-bench Verified with Claude 3.5 Sonnet](https://www.anthropic.com/research/swe-bench-sonnet) | Anthropic | 2025-01-06 | Blog | 49% with a deliberately minimal scaffold (prompt, Bash tool, Edit tool), giving control to the model; scaffold choice shifts scores for the same model. |
| 47 | [SWE-agent: Agent-Computer Interfaces](https://arxiv.org/abs/2405.15793) | Yang et al., arXiv 2405.15793 | 2024-05-06 | Paper | Origin of the ACI idea: purpose-built file view/edit/search commands raised SWE-bench pass@1 to 12.5% versus non-interactive baselines. |
| 48 | [Agentless](https://arxiv.org/abs/2407.01489) | Xia et al., arXiv 2407.01489 | 2024-07-01 | Paper | Fixed localize, repair, validate pipeline with no agent loop hit 32% on SWE-bench Lite at $0.70 per issue; the workflow baseline to beat. |

### Open-source harnesses

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 49 | [OpenHands: An Open Platform for AI Software Developers](https://arxiv.org/abs/2407.16741) | Wang et al., arXiv 2407.16741 | 2024-07-23 | Paper | Platform paper (rev. Apr 2025): pluggable agents, sandboxed execution, multi-agent delegation, and 15 integrated benchmarks. |
| 67 | [openai/codex (Codex CLI)](https://github.com/openai/codex) | OpenAI (GitHub) | Rolling (checked 2026-11-29) | Repo | Rust (codex-rs) CLI launched April 2025, Apache-2.0; sandbox, app-server and SDK live in-tree, and design decisions are recorded in issues and PRs. |
| 68 | [anthropics/claude-code](https://github.com/anthropics/claude-code) | Anthropic (GitHub) | Rolling (checked 2026-11-29) | Repo | Public repo for Claude Code issues, plugins and examples; the closed harness itself is reachable programmatically via the Agent SDK. |
| 71 | [mini-swe-agent](https://github.com/SWE-agent/mini-swe-agent) | SWE-agent team (GitHub) | Rolling (checked 2026-11-29) | Repo | About 100-line bash-only agent with linear history that the repo reports at over 74% on Verified; ideal fixed baseline harness for model comparisons. |
| 72 | [OpenHands](https://github.com/All-Hands-AI/OpenHands) | OpenHands (GitHub) | Rolling (checked 2026-11-29) | Repo | Most complete open platform: a Python agent SDK, an Agent Server API, workspaces and event history; a good codebase to read for server-style harness design. |
| 73 | [aider](https://github.com/Aider-AI/aider) | Aider-AI (GitHub) | Rolling (checked 2026-11-29) | Repo | Terminal pair-programmer that edits through text edit formats rather than tool calls; a strong reference for driving models with weak tool-calling, including local ones. |
| 74 | [goose](https://github.com/block/goose) | Block / AAIF (GitHub) | Rolling (checked 2026-11-29) | Repo | Extensible MCP- and ACP-native agent that works with any LLM; now under the aaif-goose org. |
| 75 | [opencode](https://github.com/sst/opencode) | anomalyco (GitHub) | Rolling (checked 2026-11-29) | Repo | Provider-agnostic open-source terminal coding agent; easy to point at local OpenAI-compatible endpoints. |
| 76 | [Cline](https://github.com/cline/cline) | Cline (GitHub) | Rolling (checked 2026-11-29) | Repo | Autonomous coding agent shipped as an SDK, IDE extension and CLI, with plan/act separation and human approval per step. |
| 77 | [Roo Code](https://github.com/RooCodeInc/Roo-Code) | RooCodeInc (GitHub) | Rolling (checked 2026-11-29) | Repo | Editor agent built around role modes (Code, Architect, Ask, Debug, custom), a mode-based way to split planning from editing inside one editor. |
| 78 | [Gemini CLI](https://github.com/google-gemini/gemini-cli) | Google (GitHub) | Rolling (checked 2026-11-29) | Repo | Open-source terminal agent for Gemini; per Terminal-Bench 2.1, Gemini models sometimes score higher in neutral Terminus 2 than in this CLI. |

### Harness design

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 1 | [Building effective agents](https://www.anthropic.com/engineering/building-effective-agents) | Anthropic (Schluntz, Zhang) | 2024-12-19 | Blog | Workflows (chaining, routing, orchestrator-workers, evaluator-optimizer) before autonomous agents; keep it simple, show planning, and invest in the agent-computer interface (ACI). |
| 2 | [Writing effective tools for AI agents](https://www.anthropic.com/engineering/writing-tools-for-agents) | Anthropic | 2025-09-11 | Blog | Tools are a contract with a non-deterministic caller: pick few tools, namespace them, return meaningful context, and optimise responses for token efficiency, iterating against evals. |
| 3 | [Building agents with the Claude Agent SDK](https://www.anthropic.com/engineering/building-agents-with-the-claude-agent-sdk) | Anthropic | 2025-09-29 | Blog | Claude Code SDK renamed Agent SDK: the Claude Code harness is a general loop of gather context, take action, verify work, reusable for non-coding agents. |
| 4 | [Introducing advanced tool use](https://www.anthropic.com/engineering/advanced-tool-use) | Anthropic | 2025-11-24 | Blog | Tool Search Tool (defer loading thousands of tool defs), Programmatic Tool Calling (tools invoked from a code sandbox, results kept out of context) and Tool Use Examples. |
| 8 | [Best practices for Claude Code](https://www.anthropic.com/engineering/claude-code-best-practices) | Anthropic (Claude Code docs) | Rolling (checked 2026-11-29) | Docs | Current defaults: auto mode, automatic subagent delegation and auto-compaction; your job is to supply what code cannot show, a check to run, and hard rules. |
| 9 | [Unrolling the Codex agent loop](https://openai.com/index/unrolling-the-codex-agent-loop/) | OpenAI (Michael Bolin) | 2026-01-23 | Blog | Codex CLI keeps each new prompt an exact prefix-extension of the old one to maximise prompt-cache hits; sampling cost dominates, so caching is the main efficiency lever. |
| 12 | [Introducing Codex](https://openai.com/index/introducing-codex/) | OpenAI | 2025-05-16 | Blog | Cloud agent running many tasks in parallel, each in its own sandbox preloaded with the repo; codex-1 is o3 tuned with RL on real coding tasks. |
| 91 | [How to Build an Agent](https://ampcode.com/how-to-build-an-agent) | Amp (Thorsten Ball) | 2025-04-15 | Blog | A working code-editing agent in under 400 lines: an LLM, a loop and a few tools; the rest of a harness is optimisation. |
| 93 | [Deep Agents](https://blog.langchain.com/deep-agents/) | LangChain | 2025-07-30 | Blog | Claude Code-style deep agents reduce to four parts: a planning tool, sub-agents, a file system and a detailed prompt. |

### Sandboxing

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 13 | [Inside the Codex sandbox](https://openai.com/index/inside-the-codex-sandbox/) | OpenAI (Michael Bolin) | 2026-11-18 | Blog | Permission profiles define FS and network limits; harness swaps Popen for spawn_command_under_sandbox(cmd, profile, network_proxy); :workspace keeps .git and .codex read-only. |
| 14 | [Making Claude Code safer with sandboxing](https://www.anthropic.com/engineering/claude-code-sandboxing) | Anthropic | 2025-10-20 | Blog | OS-level FS and network isolation via bubblewrap (Linux) and Seatbelt (macOS) covering spawned subprocesses; cut permission prompts by 84% internally. |
| 15 | [sandbox-runtime](https://github.com/anthropic-experimental/sandbox-runtime) | Anthropic (GitHub) | Rolling (checked 2026-11-29) | Repo | Standalone tool enforcing filesystem and network restrictions on arbitrary processes at the OS level without a container; reusable for any CLI agent you wrap. |
| 16 | [gVisor](https://gvisor.dev) | Google | Rolling (checked 2026-11-29) | Repo | Memory-safe userspace Linux kernel (now pitched as a sandbox kernel for agents): syscall-level isolation without full VM overhead. |
| 17 | [Firecracker](https://firecracker-microvm.github.io) | AWS | Rolling (checked 2026-11-29) | Repo | Secure, fast microVMs; the standard choice when untrusted agent code needs a hardware-virtualisation boundary per task. |
| 18 | [E2B](https://github.com/e2b-dev/E2B) | E2B (GitHub) | Rolling (checked 2026-11-29) | Repo | Open-source cloud sandboxes for AI-generated code with JS and Python SDKs; an off-the-shelf remote execution backend. |
| 92 | [Designing agentic loops](https://simonwillison.net/2025/Sep/30/designing-agentic-loops/) | Simon Willison | 2025-09-30 | Blog | Agent = tools in a loop; YOLO mode is only safe inside a sandbox with tightly scoped credentials. |

### Multi-agent

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 28 | [How we built our multi-agent research system](https://www.anthropic.com/engineering/multi-agent-research-system) | Anthropic | 2025-06-13 | Blog | Opus 4 lead with Sonnet 4 subagents beat single-agent Opus 4 by 90.2% on their research eval; gains come from parallel breadth and are token-hungry. |
| 29 | [Don't Build Multi-Agents](https://cognition.ai/blog/dont-build-multi-agents) | Cognition (Walden Yan) | 2025-06-12 | Blog | Share full context and traces, because actions carry implicit decisions; parallel writers with partial context produce conflicting work. |
| 31 | [Building a C compiler with parallel Claudes](https://www.anthropic.com/research/building-c-compiler) | Anthropic | 2026-02-05 | Blog | 16 agents, about 2,000 Claude Code sessions, $20,000: a 100,000-line Rust C compiler; coordination via a shared git repo and lock files in current_tasks/. |
| 32 | [Scaling long-running autonomous coding](https://cursor.com/blog/scaling-agents) | Cursor | 2026-01-14 | Blog | Flat peer agents churned on small safe edits; recursive planners plus independent workers scaled to hundreds of agents and millions of lines. |
| 34 | [Create custom subagents](https://code.claude.com/docs/en/sub-agents) | Claude Code docs | Rolling (checked 2026-11-29) | Docs | Subagents get a fresh isolated context and return only a summary; they do not inherit the conversation, which keeps the parent window clean. |
| 35 | [Orchestrate teams of Claude Code sessions](https://code.claude.com/docs/en/agent-teams) | Claude Code docs | Rolling (checked 2026-11-29) | Docs | Agent teams: separate sessions with a shared task list and direct messaging (experimental flag); use subagents when only the result matters. |

### Evals & methodology

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 36 | [Continually improving our agent harness](https://cursor.com/blog/continually-improving-agent-harness) | Cursor (Heule, Katz) | 2026-04-30 | Blog | Weeks of per-model harness tuning; tool-call errors classified with alerts on unknown-error rate; unexpected tool errors cut by an order of magnitude. |
| 38 | [Better Harness: harness hill-climbing with evals](https://www.langchain.com/blog/better-harness-a-recipe-for-harness-hill-climbing-with-evals) | LangChain | 2026-04-08 | Blog | Treat evals as training data for the harness; split optimisation and holdout sets per category to stop harness tweaks overfitting. |
| 63 | [Harbor](https://github.com/harbor-framework/harbor) | harbor-framework (GitHub) | Rolling (checked 2026-11-29) | Repo | Official Terminal-Bench 2 runner: containerised tasks locally or on cloud sandboxes, with adapters to plug in your own installed or external agent. |
| 64 | [Demystifying evals for AI agents](https://www.anthropic.com/engineering/demystifying-evals-for-ai-agents) | Anthropic | 2026-01-09 | Blog | Vocabulary and practice: tasks, multiple graders with assertions, transcripts; separate quality-benchmark and regression suites, calibrate model graders with humans. |
| 66 | [Measuring AI Ability to Complete Long Tasks](https://metr.org/blog/2025-03-19-measuring-ai-ability-to-complete-long-tasks/) | METR | 2025-03-19 | Report | 50%-success task length has doubled about every 7 months for 6 years; the trend that makes long-horizon harness features matter. |

### Local models

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 79 | [Devstral 2 and Mistral Vibe CLI](https://mistral.ai/news/devstral-2-vibe-cli/) | Mistral AI | 2025-12-09 | Blog | Devstral 2 (123B dense, 256K ctx) and Apache-2.0 Devstral Small 2 (24B, single GPU) plus open Vibe CLI with ACP and config.toml local providers. |
| 80 | [Qwen3-Coder: Agentic Coding in the World](https://qwenlm.github.io/blog/qwen3-coder/) | Qwen team | 2025-07-22 | Blog | 480B-A35B open agentic coder trained with long-horizon agent RL, shipped with the Qwen Code CLI. |
| 81 | [Qwen3-Coder-Next model card](https://huggingface.co/Qwen/Qwen3-Coder-Next) | Qwen team (Hugging Face) | 2026-02-03 (approx.) | Repo | 80B total, 3B active, built for coding agents and local use; card self-reports 70.6 Verified, 44.3 SWE-Bench Pro, 36.2 Terminal-Bench 2.0. |
| 82 | [Claude Code with Anthropic API compatibility](https://ollama.com/blog/claude) | Ollama | 2026-01-16 | Blog | Ollama speaks the Anthropic Messages API, so Claude Code runs against local models via ANTHROPIC_BASE_URL; mind the default context length. |
| 83 | [llama.cpp issue 19494: cache reuse differs by API](https://github.com/ggml-org/llama.cpp/issues/19494) | ggml-org/llama.cpp (GitHub) | 2026-02-10 | Report | Qwen3-Coder-Next prompt-cache reuse differed between llama-server's OpenAI- and Anthropic-compatible endpoints: verify prefix caching per endpoint. |

### Protocols & integration

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 11 | [Unlocking the Codex harness: how we built the App Server](https://openai.com/index/unlocking-the-codex-harness/) | OpenAI | 2026-02-04 | Blog | All Codex surfaces share one harness behind a bidirectional JSON-RPC App Server (threads, turns, streamed items); MCP semantics were tried first and did not fit. |
| 69 | [claude-agent-sdk-python](https://github.com/anthropics/claude-agent-sdk-python) | Anthropic (GitHub) | Rolling (checked 2026-11-29) | Repo | Drive Claude Code's loop, tools, hooks and subagents from Python; the natural integration point for an outer orchestrator. |
| 70 | [Cursor Agent CLI](https://cursor.com/blog/cli) | Cursor | 2025-08-07 | Blog | Cursor Agent available from the terminal and headless, so it can be scripted from CI or an external orchestrator. |
| 89 | [MCP specification 2025-11-25](https://modelcontextprotocol.io/specification/2025-11-25) | Model Context Protocol | 2025-11-25 | Docs | Current spec revision: tools, resources, prompts, plus elicitation, progress, cancellation and logging utilities. |
| 90 | [AGENTS.md](https://agents.md) | agents.md (open format) | Rolling (checked 2026-11-29) | Docs | Vendor-neutral README for agents, used by over 60k projects and read by Codex, Jules, Factory, Aider, goose, opencode and others: one instruction file for every CLI. |

### Routing & serving

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 84 | [vLLM tool calling](https://docs.vllm.ai/en/latest/features/tool_calling.html) | vLLM docs | Rolling (checked 2026-11-29) | Docs | Agent use needs --enable-auto-tool-choice and the right --tool-call-parser per model family; parser mismatch is the usual local-agent failure. |
| 85 | [llama.cpp](https://github.com/ggml-org/llama.cpp) | ggml-org (GitHub) | Rolling (checked 2026-11-29) | Repo | llama-server exposes OpenAI- and Anthropic-compatible endpoints over GGUF quantised models; the CPU and consumer-GPU path. |
| 86 | [mlx-lm](https://github.com/ml-explore/mlx-lm) | Apple ml-explore (GitHub) | Rolling (checked 2026-11-29) | Repo | Run and serve LLMs on Apple silicon with MLX; the Mac-native local backend. |
| 87 | [LiteLLM](https://github.com/BerriAI/litellm) | BerriAI (GitHub) | Rolling (checked 2026-11-29) | Repo | Gateway translating 100+ providers (incl. vLLM) to one format, with cost tracking, load balancing and fallbacks: a routing layer for mixed cloud and local models. |
| 88 | [RouteLLM](https://arxiv.org/abs/2406.18665) | Ong et al. (LMSYS), arXiv 2406.18665 | 2024-06-26 | Paper | Routers trained on preference data pick strong vs weak model per query, cutting cost over 2x in some cases without quality loss, and transfer to new model pairs. |

### Long-horizon

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 10 | [Harness engineering: leveraging Codex in an agent-first world](https://openai.com/index/harness-engineering/) | OpenAI (Ryan Lopopolo) | 2026-02-11 | Blog | Five months, about 1M lines, zero hand-written code; lesson: give Codex a map, not a 1,000-page manual. AGENTS.md becomes an index into mechanically checked docs. |
| 30 | [Effective harnesses for long-running agents](https://www.anthropic.com/engineering/effective-harnesses-for-long-running-agents) | Anthropic | 2025-11-26 | Blog | Initializer agent writes a feature list and claude-progress file; each coding session works one feature, commits to git and leaves a clean state for the next context window. |
| 33 | [Long-running Claude for scientific computing](https://www.anthropic.com/research/long-running-claude) | Anthropic | 2026-03-23 | Blog | Test oracles, persistent memory and orchestration patterns let agent teams run autonomously for hours; humans plan up front, not per step. |
| 94 | [AlphaEvolve](https://arxiv.org/abs/2506.13131) | Novikov et al. (Google DeepMind), arXiv 2506.13131 | 2025-06-16 | Paper | Evolutionary loop of LLM code edits scored by automated evaluators; shows what a strong machine-checkable objective lets a harness do. |

### Models & training

| # | Title | Source | Date | Type | Takeaway |
| ---: | --- | --- | --- | --- | --- |
| 50 | [SWE-smith: Scaling Data for SWE Agents](https://arxiv.org/abs/2504.21798) | Yang et al., arXiv 2504.21798 | 2025-04-30 | Paper | Synthesises 50k test-breaking tasks from 128 repos; SWE-agent-LM-32B reaches 40.2% on Verified. Template for generating your own harness evals. |
| 51 | [Composer: building a fast frontier model with RL](https://cursor.com/blog/composer) | Cursor | 2025-10-29 | Blog | MoE model RL-trained inside the Cursor harness and its tools; frontier-level coding at about 4x the generation speed of similar models. |
| 52 | [A technical report on Composer 2](https://cursor.com/blog/composer-2-technical-report) | Cursor | 2026-03-27 | Report | Continued pretraining on open Kimi K2.5 then large-scale RL closely emulating the real Cursor environment: model and harness co-trained. |

## Coverage

| Category | Entries |
| --- | ---: |
| Context & memory | 12 |
| Benchmarks | 11 |
| Harness ablations | 11 |
| Open-source harnesses | 11 |
| Harness design | 9 |
| Sandboxing | 7 |
| Multi-agent | 6 |
| Evals & methodology | 5 |
| Local models | 5 |
| Protocols & integration | 5 |
| Routing & serving | 5 |
| Long-horizon | 4 |
| Models & training | 3 |
| **Total** | **94** |

62 dated entries are from 2025-2026; 28 are living repos, docs or leaderboards with no single publication date.

## Method and caveats

1. Every URL returned HTTP 200 when fetched on 29 Nov 2026. Dates come from page metadata, the arXiv v1 submission date, or the byline on the page.

2. Rolling means a repo, docs page or leaderboard that changes continuously; the date shown is when it was checked. Terminal-Bench 2.1 and Qwen3-Coder-Next are marked approx. because the page itself gives no clear date.

3. Numbers are quoted as the source states them. Vendor numbers (Factory, Cursor, LangChain, model cards) are self-reported and not independently replicated.

4. Not yet covered in v1: Sourcegraph Amp's later engineering posts, Cursor background-agent internals, OpenAI /responses/compact docs, and the per-model local-agent results at swebench.com. Planned for v2.
