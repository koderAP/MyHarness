# Contributing to MyHarness

MyHarness is licensed under Apache-2.0. Contributions should include a
Developer Certificate of Origin (`git commit -s`).

## Adding an Agent Adapter

Every backend implements `adapter.AgentAdapter` in `internal/adapter/adapter.go`:

- `ID() string` — unique backend name (`codex`, `claude`, `cursor`, `native`, ...).
- `Capabilities() Caps` — declares streaming input, interrupt, fork, structured output, usage reporting, etc.
- `Start(ctx, spec, sink) (RunHandle, error)` — spawns the backend inside `spec.Workdir`, streams raw lines + normalized canonical events into `sink`, and returns a `RunHandle` for cancel/kill/wait.
- `NormalizeLine(raw []byte) ([]events.Event, error)` — pure normalizer used both live and during `harness reproject` so normalizer bugs can be fixed without re-running models.

### Canonical Event Kinds

- `run.started` / `run.ended`
- `msg.delta` / `msg.final`
- `tool.call` / `tool.result`
- `approval.req` / `approval.res`
- `usage`
- `checkpoint`

### Golden-File Tests

Every adapter must include golden JSONL fixtures in `internal/adapter/<name>/testdata/`
that verify raw backend output normalizes cleanly into canonical events and usage metrics.

## Security Hygiene

- Never commit `.env` files, API keys, or vendor auth dumps.
- Never bundle vendor binaries or ToS-encumbered prompts.
