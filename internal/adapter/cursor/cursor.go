package cursor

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
	"github.com/myharness/harness/internal/events"
)

// Adapter drives the Cursor CLI in headless print mode (`agent -p --output-format stream-json`).
type Adapter struct {
	Binary string
}

// New creates a Cursor agent thin CLI adapter.
func New() *Adapter {
	return &Adapter{Binary: "agent"}
}

func (a *Adapter) ID() string { return "cursor" }

func (a *Adapter) Capabilities() adapter.Caps {
	return adapter.Caps{
		StreamingInput:   false,
		SoftInterrupt:    false,
		Fork:             false,
		StructuredOutput: false,
		TokenUsage:       false, // Cursor print mode reports duration_ms, not tokens/USD
		NativeUSD:        false,
		Approvals:        false, // deep `agent acp` client in M2
	}
}

// BuildArgs builds CLI flags for `agent -p --output-format stream-json`.
func (a *Adapter) BuildArgs(spec adapter.RunSpec) []string {
	args := []string{"-p", "--output-format", "stream-json"}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Permissions == adapter.PermFull {
		args = append(args, "--force")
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
		bin = "agent"
	}
	cmd := exec.Command(bin, a.BuildArgs(spec)...)
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	env := os.Environ()
	for k, v := range spec.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Env = env

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("cursor stdout pipe: %w", err)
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

	stopCancel := context.AfterFunc(ctx, func() {
		_ = h.Kill()
	})

	go func() {
		defer stopCancel()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

		var finalText string
		var lastErr string
		sawResult := false

		for scanner.Scan() {
			raw := append([]byte(nil), scanner.Bytes()...)
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			var peek struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &peek) == nil && peek.Type == "result" {
				sawResult = true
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
			} else if !sawResult {
				outcome.Error = fmt.Sprintf("cursor stream ended without result: %v", waitErr)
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

// --- Cursor stream-json Normalizer ---

type cursorEnvelope struct {
	Type       string          `json:"type"`
	Subtype    string          `json:"subtype,omitempty"`
	SessionID  string          `json:"session_id,omitempty"`
	Model      string          `json:"model,omitempty"`
	CallID     string          `json:"call_id,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Result     string          `json:"result,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
	Message    *cursorMessage  `json:"message,omitempty"`
	ToolCall   json.RawMessage `json:"tool_call,omitempty"`
}

type cursorMessage struct {
	Role    string              `json:"role,omitempty"`
	Content []cursorContentPart `json:"content,omitempty"`
}

type cursorContentPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// NormalizeLine maps a single `agent -p --output-format stream-json` NDJSON line into canonical events.
func (a *Adapter) NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error) {
	var env cursorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", nil
	}

	switch env.Type {
	case "system":
		if env.Subtype == "init" && env.SessionID != "" {
			ev, err := events.NewEvent(runID, events.KindMsgDelta, "", env.SessionID, events.MsgPayload{
				Role:      "system",
				Text:      "cursor session initialized",
				SessionID: env.SessionID,
			})
			if err != nil {
				return nil, env.SessionID, err
			}
			return []events.Event{ev}, env.SessionID, nil
		}
		return nil, env.SessionID, nil

	case "assistant":
		if env.Message == nil {
			return nil, env.SessionID, nil
		}
		var parts []string
		for _, p := range env.Message.Content {
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		}
		if len(parts) == 0 {
			return nil, env.SessionID, nil
		}
		ev, err := events.NewEvent(runID, events.KindMsgFinal, "", env.SessionID, events.MsgPayload{
			Role:      "assistant",
			Text:      strings.Join(parts, "\n"),
			SessionID: env.SessionID,
		})
		if err != nil {
			return nil, env.SessionID, err
		}
		return []events.Event{ev}, env.SessionID, nil

	case "tool_call":
		name, detail, files := parseCursorToolCall(env.ToolCall)
		if env.Subtype == "started" {
			ev, err := events.NewEvent(runID, events.KindToolCall, "", env.CallID, events.ToolCallPayload{
				CallID:  env.CallID,
				Name:    name,
				Command: detail,
				Args:    env.ToolCall,
			})
			if err != nil {
				return nil, env.SessionID, err
			}
			return []events.Event{ev}, env.SessionID, nil
		}
		if env.Subtype == "completed" {
			ev, err := events.NewEvent(runID, events.KindToolResult, env.CallID, env.CallID, events.ToolResultPayload{
				CallID: env.CallID,
				Name:   name,
				Status: "completed",
				Files:  files,
			})
			if err != nil {
				return nil, env.SessionID, err
			}
			return []events.Event{ev}, env.SessionID, nil
		}
		return nil, env.SessionID, nil

	case "result":
		var out []events.Event
		if env.Result != "" {
			if ev, err := events.NewEvent(runID, events.KindMsgFinal, "", env.SessionID, events.MsgPayload{
				Role:      "assistant",
				Text:      env.Result,
				SessionID: env.SessionID,
			}); err == nil {
				out = append(out, ev)
			}
		}
		var err error
		if env.IsError {
			msg := env.Result
			if msg == "" {
				msg = "cursor run failed"
			}
			err = errors.New(msg)
		}
		return out, env.SessionID, err
	}

	return nil, env.SessionID, nil
}

func parseCursorToolCall(raw json.RawMessage) (name, detail string, files []string) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return "tool", "", nil
	}
	for k, v := range m {
		name = strings.TrimSuffix(k, "ToolCall")
		var inner struct {
			Args map[string]any `json:"args"`
		}
		if json.Unmarshal(v, &inner) == nil && inner.Args != nil {
			for _, key := range []string{"command", "path", "file_path"} {
				if s, ok := inner.Args[key].(string); ok && s != "" {
					detail = s
					if key == "path" || key == "file_path" {
						files = append(files, s)
					}
					break
				}
			}
		}
		break
	}
	if name == "" {
		name = "tool"
	}
	return name, detail, files
}
