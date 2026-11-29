package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
)

// Adapter drives Claude Code in headless print mode (`claude -p --output-format stream-json --verbose`).
type Adapter struct {
	Binary string
	Prices *cost.PriceTable
	Bare   bool // pass --bare for reproducible runs (requires ANTHROPIC_API_KEY)
}

// New creates a Claude Code thin CLI adapter.
func New(prices *cost.PriceTable) *Adapter {
	if prices == nil {
		prices = cost.DefaultPriceTable()
	}
	return &Adapter{
		Binary: "claude",
		Prices: prices,
	}
}

func (a *Adapter) ID() string { return "claude" }

func (a *Adapter) Capabilities() adapter.Caps {
	return adapter.Caps{
		StreamingInput:   false,
		SoftInterrupt:    true, // SIGINT cleanly stops claude -p
		Fork:             false,
		StructuredOutput: true,
		TokenUsage:       true,
		NativeUSD:        true,
		Approvals:        false, // deep SDK sidecar in M2
	}
}

// BuildArgs builds CLI flags for `claude -p`.
func (a *Adapter) BuildArgs(spec adapter.RunSpec) []string {
	args := []string{"-p", spec.Prompt, "--output-format", "stream-json", "--verbose"}
	if a.Bare {
		args = append(args, "--bare")
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.ResumeHandle != "" {
		args = append(args, "--resume", spec.ResumeHandle)
	}
	if spec.SystemAppend != "" {
		args = append(args, "--append-system-prompt", spec.SystemAppend)
	}
	if spec.Budget.MaxUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(spec.Budget.MaxUSD, 'f', 4, 64))
	}
	switch spec.Permissions {
	case adapter.PermReadOnly:
		args = append(args, "--permission-mode", "plan")
	case adapter.PermEditWorkspace, adapter.PermEditExec:
		args = append(args, "--permission-mode", "acceptEdits")
	case adapter.PermFull:
		args = append(args, "--permission-mode", "bypassPermissions")
	}
	return args
}

func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	bin := a.Binary
	if bin == "" {
		bin = "claude"
	}
	args := a.BuildArgs(spec)
	cmd := exec.Command(bin, args...)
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
		return nil, fmt.Errorf("claude stdout pipe: %w", err)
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
		model := spec.Model

		for scanner.Scan() {
			raw := append([]byte(nil), scanner.Bytes()...)
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			// Capture model from system/init when not explicitly specified.
			if model == "" {
				var initPeek struct {
					Type  string `json:"type"`
					Model string `json:"model"`
				}
				if json.Unmarshal(raw, &initPeek) == nil && initPeek.Type == "system" && initPeek.Model != "" {
					model = initPeek.Model
				}
			}

			evs, sessionID, normErr := a.NormalizeLine(spec.RunID, model, raw)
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

// --- Claude Code stream-json Normalizer ---

type claudeEnvelope struct {
	Type         string          `json:"type"`
	Subtype      string          `json:"subtype,omitempty"`
	SessionID    string          `json:"session_id,omitempty"`
	Model        string          `json:"model,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	Result       string          `json:"result,omitempty"`
	TotalCostUSD float64         `json:"total_cost_usd,omitempty"`
	Message      *claudeMessage  `json:"message,omitempty"`
	Usage        *claudeUsage    `json:"usage,omitempty"`
}

type claudeMessage struct {
	ID      string               `json:"id,omitempty"`
	Role    string               `json:"role,omitempty"`
	Model   string               `json:"model,omitempty"`
	Content []claudeContentBlock `json:"content,omitempty"`
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

// NormalizeLine converts a single `claude -p --output-format stream-json` NDJSON line into canonical events.
func (a *Adapter) NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error) {
	var env claudeEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", nil
	}

	switch env.Type {
	case "system":
		if env.Subtype == "init" && env.SessionID != "" {
			ev, err := events.NewEvent(runID, events.KindMsgDelta, "", env.SessionID, events.MsgPayload{
				Role:      "system",
				Text:      "claude session initialized",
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
		var out []events.Event
		for _, blk := range env.Message.Content {
			switch blk.Type {
			case "text":
				if strings.TrimSpace(blk.Text) == "" {
					continue
				}
				if ev, err := events.NewEvent(runID, events.KindMsgFinal, "", env.Message.ID, events.MsgPayload{
					Role:      "assistant",
					Text:      blk.Text,
					SessionID: env.SessionID,
				}); err == nil {
					out = append(out, ev)
				}
			case "tool_use":
				cmdStr := extractClaudeToolCmd(blk.Name, blk.Input)
				if ev, err := events.NewEvent(runID, events.KindToolCall, "", blk.ID, events.ToolCallPayload{
					CallID:  blk.ID,
					Name:    strings.ToLower(blk.Name),
					Args:    blk.Input,
					Command: cmdStr,
				}); err == nil {
					out = append(out, ev)
				}
			}
		}
		return out, env.SessionID, nil

	case "user":
		if env.Message == nil {
			return nil, env.SessionID, nil
		}
		var out []events.Event
		for _, blk := range env.Message.Content {
			if blk.Type != "tool_result" {
				continue
			}
			status := "completed"
			if blk.IsError {
				status = "failed"
			}
			if ev, err := events.NewEvent(runID, events.KindToolResult, blk.ToolUseID, blk.ToolUseID, events.ToolResultPayload{
				CallID: blk.ToolUseID,
				Name:   "tool",
				Output: string(blk.Content),
				Status: status,
			}); err == nil {
				out = append(out, ev)
			}
		}
		return out, env.SessionID, nil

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
		if env.Usage != nil || env.TotalCostUSD > 0 {
			effModel := model
			if effModel == "" {
				effModel = "claude-sonnet-4-6"
			}
			var inTok, cachedTok, outTok int64
			if env.Usage != nil {
				cachedTok = env.Usage.CacheReadInputTokens
				inTok = env.Usage.InputTokens + env.Usage.CacheReadInputTokens + env.Usage.CacheCreationInputTokens
				outTok = env.Usage.OutputTokens
			}
			priced := a.Prices.Price(effModel, inTok, cachedTok, outTok, 0)
			costUSD := priced.CostUSD
			estimated := priced.Estimated
			if env.TotalCostUSD > 0 {
				costUSD = env.TotalCostUSD
				estimated = false
			}
			if ev, err := events.NewEvent(runID, events.KindUsage, "", "result", events.UsagePayload{
				Model:             effModel,
				InputTokens:       inTok,
				CachedInputTokens: cachedTok,
				OutputTokens:      outTok,
				CostUSD:           costUSD,
				CacheSavingsUSD:   priced.CacheSavingsUSD,
				Estimated:         estimated,
			}); err == nil {
				out = append(out, ev)
			}
		}
		var err error
		if env.IsError {
			msg := env.Result
			if msg == "" {
				msg = "claude run failed"
			}
			err = errors.New(msg)
		}
		return out, env.SessionID, err
	}

	return nil, env.SessionID, nil
}

func extractClaudeToolCmd(name string, input json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(input, &m); err != nil {
		return ""
	}
	for _, key := range []string{"command", "file_path", "path", "pattern"} {
		if v, ok := m[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}
