package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
)

// Adapter drives the Codex CLI (`codex exec --json` / `codex exec resume --json`).
type Adapter struct {
	Binary string
	Prices *cost.PriceTable
}

// New creates a Codex CLI adapter with the given price table.
func New(prices *cost.PriceTable) *Adapter {
	if prices == nil {
		prices = cost.DefaultPriceTable()
	}
	return &Adapter{
		Binary: "codex",
		Prices: prices,
	}
}

func (a *Adapter) ID() string { return "codex" }

func (a *Adapter) Capabilities() adapter.Caps {
	return adapter.Caps{
		StreamingInput:   false,
		SoftInterrupt:    false,
		Fork:             true,
		StructuredOutput: true,
		TokenUsage:       true,
		NativeUSD:        false, // priced by harness PriceTable
		Approvals:        false, // thin exec mode; deep app-server in M2
	}
}

// BuildArgs constructs the CLI arguments for `codex exec`.
func (a *Adapter) BuildArgs(spec adapter.RunSpec) []string {
	if spec.ResumeHandle != "" {
		args := []string{"exec", "resume", "--json", "--skip-git-repo-check", "--all"}
		if spec.Model != "" {
			args = append(args, "-m", spec.Model)
		}
		if spec.ReasoningEffort != "" {
			args = append(args, "-c", "model_reasoning_effort="+spec.ReasoningEffort)
		}
		for _, img := range spec.Images {
			if img != "" {
				args = append(args, "-i", img)
			}
		}
		args = append(args, spec.ResumeHandle)
		if spec.Prompt != "" {
			args = append(args, spec.Prompt)
		}
		return args
	}

	args := []string{"exec", "--json", "--skip-git-repo-check"}
	if spec.Workdir != "" {
		args = append(args, "-C", spec.Workdir)
	}
	if spec.Model != "" {
		args = append(args, "-m", spec.Model)
	}
	if spec.ReasoningEffort != "" {
		args = append(args, "-c", "model_reasoning_effort="+spec.ReasoningEffort)
	}
	switch spec.Permissions {
	case adapter.PermReadOnly, "":
		args = append(args, "-s", "read-only")
	case adapter.PermEditWorkspace, adapter.PermEditExec:
		args = append(args, "-s", "workspace-write")
	case adapter.PermFull:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	default:
		args = append(args, "-s", "read-only")
	}
	if spec.OutputSchemaPath != "" {
		args = append(args, "--output-schema", spec.OutputSchemaPath)
	}
	for _, img := range spec.Images {
		if img != "" {
			args = append(args, "-i", img)
		}
	}
	prompt := spec.Prompt
	if spec.SystemAppend != "" {
		prompt = spec.SystemAppend + "\n\n" + prompt
	}
	args = append(args, prompt)
	return args
}

func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	bin := a.Binary
	if bin == "" {
		bin = "codex"
	}
	args := a.BuildArgs(spec)
	cmd := exec.Command(bin, args...)
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	// Put child in its own process group so Kill() cleanly stops all descendants.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Inherit base env and overlay per-run secrets (never mutating daemon env).
	env := os.Environ()
	for k, v := range spec.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Env = env

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("codex stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}

	h := &runHandle{
		cmd:  cmd,
		done: make(chan adapter.RunOutcome, 1),
	}

	// Cancel watcher: if caller ctx is cancelled, kill process group.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = h.Kill()
	})

	go func() {
		defer stopCancel()
		scanner := bufio.NewScanner(stdout)
		// Allow large tool outputs / diffs on a single JSONL line (up to 16 MB).
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

		var finalText string
		var lastErr string

		for scanner.Scan() {
			raw := append([]byte(nil), scanner.Bytes()...)
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			evs, sessionID, normErr := a.NormalizeLine(spec.RunID, spec.Model, raw)
			if sessionID != "" {
				h.setResumeHandle(sessionID)
			}
			if normErr != nil {
				lastErr = normErr.Error()
			}
			if len(evs) == 0 {
				_ = sink.EmitRaw(raw)
				continue
			}
			for i, ev := range evs {
				if ev.Kind == events.KindMsgFinal {
					var mp events.MsgPayload
					if json.Unmarshal(ev.Payload, &mp) == nil && mp.Text != "" {
						finalText = mp.Text
					}
				}
				var lineForStore []byte
				if i == 0 {
					lineForStore = raw
				}
				_ = sink.Emit(ev, lineForStore)
			}
		}

		waitErr := cmd.Wait()
		outcome := adapter.RunOutcome{
			FinalText:    finalText,
			ResumeHandle: h.ResumeHandle(),
		}

		switch {
		case h.wasKilled():
			outcome.Status = "cancelled"
			if ctx.Err() != nil {
				outcome.Error = ctx.Err().Error()
			}
		case waitErr != nil:
			outcome.Status = "failed"
			msg := strings.TrimSpace(stderrBuf.String())
			if lastErr != "" {
				outcome.Error = lastErr
			} else if msg != "" {
				outcome.Error = fmt.Sprintf("%v: %s", waitErr, msg)
			} else {
				outcome.Error = waitErr.Error()
			}
		case lastErr != "":
			outcome.Status = "failed"
			outcome.Error = lastErr
		default:
			outcome.Status = "completed"
		}

		h.done <- outcome
		close(h.done)
	}()

	return h, nil
}

type runHandle struct {
	cmd    *exec.Cmd
	done   chan adapter.RunOutcome
	mu     sync.Mutex
	resume string
	killed bool
}

func (h *runHandle) setResumeHandle(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resume = id
}

func (h *runHandle) ResumeHandle() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resume
}

func (h *runHandle) wasKilled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.killed
}

func (h *runHandle) Interrupt() error {
	if h.cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-h.cmd.Process.Pid, syscall.SIGINT)
}

func (h *runHandle) Kill() error {
	h.mu.Lock()
	h.killed = true
	h.mu.Unlock()

	if h.cmd.Process == nil {
		return nil
	}
	pid := h.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}()
	return nil
}

func (h *runHandle) Wait() adapter.RunOutcome {
	return <-h.done
}

// --- Codex JSONL Normalizer ---

type codexEnvelope struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id,omitempty"`
	Model    string          `json:"model,omitempty"`
	Item     json.RawMessage `json:"item,omitempty"`
	Usage    *codexUsage     `json:"usage,omitempty"`
	Error    json.RawMessage `json:"error,omitempty"`
	Message  string          `json:"message,omitempty"`
}

type codexUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

type codexItem struct {
	ID               string             `json:"id"`
	Type             string             `json:"type"`
	Text             string             `json:"text,omitempty"`
	Command          string             `json:"command,omitempty"`
	AggregatedOutput string             `json:"aggregated_output,omitempty"`
	ExitCode         *int               `json:"exit_code,omitempty"`
	Status           string             `json:"status,omitempty"`
	Changes          []codexFileChange  `json:"changes,omitempty"`
	Server           string             `json:"server,omitempty"`
	Tool             string             `json:"tool,omitempty"`
	Arguments        json.RawMessage    `json:"arguments,omitempty"`
	Result           json.RawMessage    `json:"result,omitempty"`
	Query            string             `json:"query,omitempty"`
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// NormalizeLine maps a single `codex exec --json` NDJSON line into canonical harness events.
func (a *Adapter) NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error) {
	var env codexEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		// Non-JSON warning lines (e.g. PATH alias warnings) are preserved in raw_events without failing.
		return nil, "", nil
	}

	switch env.Type {
	case "thread.started":
		if env.ThreadID != "" {
			ev, err := events.NewEvent(runID, events.KindMsgDelta, "", env.ThreadID, events.MsgPayload{
				Role:      "system",
				Text:      "codex thread started",
				SessionID: env.ThreadID,
			})
			if err != nil {
				return nil, env.ThreadID, err
			}
			return []events.Event{ev}, env.ThreadID, nil
		}
		return nil, "", nil

	case "item.started":
		var item codexItem
		if err := json.Unmarshal(env.Item, &item); err != nil {
			return nil, "", nil
		}
		switch item.Type {
		case "command_execution":
			ev, err := events.NewEvent(runID, events.KindToolCall, "", item.ID, events.ToolCallPayload{
				CallID:  item.ID,
				Name:    "shell",
				Command: item.Command,
			})
			return singleOrNil(ev, err), "", err
		case "mcp_tool_call":
			name := item.Tool
			if item.Server != "" {
				name = item.Server + "." + item.Tool
			}
			ev, err := events.NewEvent(runID, events.KindToolCall, "", item.ID, events.ToolCallPayload{
				CallID: item.ID,
				Name:   name,
				Args:   item.Arguments,
			})
			return singleOrNil(ev, err), "", err
		case "web_search":
			ev, err := events.NewEvent(runID, events.KindToolCall, "", item.ID, events.ToolCallPayload{
				CallID:  item.ID,
				Name:    "web_search",
				Command: item.Query,
			})
			return singleOrNil(ev, err), "", err
		}
		return nil, "", nil

	case "item.completed":
		var item codexItem
		if err := json.Unmarshal(env.Item, &item); err != nil {
			return nil, "", nil
		}
		switch item.Type {
		case "agent_message":
			ev, err := events.NewEvent(runID, events.KindMsgFinal, "", item.ID, events.MsgPayload{
				Role: "assistant",
				Text: item.Text,
			})
			return singleOrNil(ev, err), "", err

		case "reasoning":
			ev, err := events.NewEvent(runID, events.KindMsgDelta, "", item.ID, events.MsgPayload{
				Role: "reasoning",
				Text: item.Text,
			})
			return singleOrNil(ev, err), "", err

		case "command_execution":
			status := item.Status
			if status == "" {
				status = "completed"
			}
			ev, err := events.NewEvent(runID, events.KindToolResult, item.ID, item.ID, events.ToolResultPayload{
				CallID:   item.ID,
				Name:     "shell",
				Output:   item.AggregatedOutput,
				ExitCode: item.ExitCode,
				Status:   status,
			})
			return singleOrNil(ev, err), "", err

		case "file_change":
			files := make([]string, 0, len(item.Changes))
			for _, ch := range item.Changes {
				if ch.Path != "" {
					files = append(files, ch.Path)
				}
			}
			ev, err := events.NewEvent(runID, events.KindToolResult, item.ID, item.ID, events.ToolResultPayload{
				CallID: item.ID,
				Name:   "file_change",
				Status: item.Status,
				Files:  files,
			})
			return singleOrNil(ev, err), "", err

		case "mcp_tool_call":
			name := item.Tool
			if item.Server != "" {
				name = item.Server + "." + item.Tool
			}
			ev, err := events.NewEvent(runID, events.KindToolResult, item.ID, item.ID, events.ToolResultPayload{
				CallID: item.ID,
				Name:   name,
				Output: string(item.Result),
				Status: item.Status,
			})
			return singleOrNil(ev, err), "", err
		}
		return nil, "", nil

	case "turn.completed":
		if env.Usage == nil {
			return nil, "", nil
		}
		effModel := model
		if env.Model != "" {
			effModel = env.Model
		}
		if effModel == "" {
			effModel = "gpt-5.3-codex"
		}
		priced := a.Prices.Price(
			effModel,
			env.Usage.InputTokens,
			env.Usage.CachedInputTokens,
			env.Usage.OutputTokens,
			env.Usage.ReasoningOutputTokens,
		)
		ev, err := events.NewEvent(runID, events.KindUsage, "", "turn.completed", events.UsagePayload{
			Model:             effModel,
			InputTokens:       env.Usage.InputTokens,
			CachedInputTokens: env.Usage.CachedInputTokens,
			OutputTokens:      env.Usage.OutputTokens,
			ReasoningTokens:   env.Usage.ReasoningOutputTokens,
			CostUSD:           priced.CostUSD,
			CacheSavingsUSD:   priced.CacheSavingsUSD,
			Estimated:         priced.Estimated,
		})
		return singleOrNil(ev, err), "", err

	case "turn.failed", "error":
		msg := env.Message
		if msg == "" && len(env.Error) > 0 {
			msg = string(env.Error)
		}
		if msg == "" {
			msg = env.Type
		}
		ev, _ := events.NewEvent(runID, events.KindMsgDelta, "", env.Type, events.MsgPayload{
			Role: "system",
			Text: "error: " + msg,
		})
		return singleOrNil(ev, nil), "", errors.New(msg)
	}

	return nil, "", nil
}

func singleOrNil(ev events.Event, err error) []events.Event {
	if err != nil {
		return nil
	}
	return []events.Event{ev}
}
