package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/sys1"
)

const defaultSystemPrompt = `You are a concise, disciplined coding agent running inside MyHarness.
You have 5 tools: view, search, edit, run, submit.
Rules:
1. Inspect files with search() and view() before editing.
2. Make minimal, exact edits with edit(); syntax errors are rejected automatically.
3. Verify your work with run() (e.g. tests or build) before calling submit().
4. Never repeat the exact same failing tool call; change approach if a tool returns an error.
5. Call submit(summary) as soon as the task is complete.`

// Adapter implements a harness-owned agent loop over any OpenAI-compatible /v1/chat/completions
// endpoint (Ollama, llama-server --jinja, mlx_lm.server, or cloud OpenAI-compatible APIs).
type Adapter struct {
	BaseURL      string
	APIKey       string
	DefaultModel string
	MaxSteps     int
	Mask         MaskConfig
	Prices       *cost.PriceTable
	HTTPClient   *http.Client
}

// New creates a native local/OpenAI-compatible loop adapter.
func New(prices *cost.PriceTable) *Adapter {
	if prices == nil {
		prices = cost.DefaultPriceTable()
	}
	baseURL := os.Getenv("HARNESS_LOCAL_BASE_URL")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:11434/v1"
	}
	apiKey := os.Getenv("HARNESS_LOCAL_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	return &Adapter{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		APIKey:       apiKey,
		DefaultModel: "ollama/qwen3:8b",
		MaxSteps:     20,
		Mask: MaskConfig{
			KeepRecentToolOutputs: 4,
			ThresholdChars:        320,
		},
		Prices:     prices,
		HTTPClient: &http.Client{Timeout: 5 * time.Minute},
	}
}

func (a *Adapter) ID() string { return "native" }

func (a *Adapter) Capabilities() adapter.Caps {
	return adapter.Caps{
		StreamingInput:   false,
		SoftInterrupt:    true,
		Fork:             true,
		StructuredOutput: true,
		TokenUsage:       true,
		NativeUSD:        false,
		Approvals:        false,
	}
}

func (a *Adapter) NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error) {
	// Native adapter emits canonical events directly during the loop.
	return nil, "", nil
}

func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	loopCtx, cancel := context.WithCancel(ctx)
	h := &runHandle{
		cancel: cancel,
		done:   make(chan adapter.RunOutcome, 1),
	}

	go func() {
		defer cancel()
		outcome := a.runLoop(loopCtx, spec, sink)
		h.done <- outcome
		close(h.done)
	}()

	return h, nil
}

type chatRequest struct {
	Model           string        `json:"model"`
	Messages        []ChatMessage `json:"messages"`
	Tools           []ToolSpec    `json:"tools,omitempty"`
	Temperature     *float64      `json:"temperature,omitempty"`
	MaxTokens       int           `json:"max_tokens,omitempty"`
	PromptCacheKey  string        `json:"prompt_cache_key,omitempty"`
	Think           *bool         `json:"think,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int         `json:"index"`
		FinishReason string      `json:"finish_reason"`
		Message      ChatMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details,omitempty"`
		CompletionTokensDetails *struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details,omitempty"`
	} `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (a *Adapter) runLoop(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) adapter.RunOutcome {
	modelName := spec.Model
	if modelName == "" {
		modelName = a.DefaultModel
	}
	isSys1 := sys1.IsPreset(modelName)

	baseURL := a.BaseURL
	if isSys1 && (baseURL == "" || baseURL == "http://127.0.0.1:11434/v1") {
		baseURL = sys1.ResolveBaseURL("")
	}
	if v := spec.Env["HARNESS_LOCAL_BASE_URL"]; v != "" {
		baseURL = strings.TrimRight(v, "/")
	}
	apiKey := a.APIKey
	if v := spec.Env["HARNESS_LOCAL_API_KEY"]; v != "" {
		apiKey = v
	}

	// Strip local provider prefix (e.g. "ollama/qwen3:8b" -> "qwen3:8b") for the wire request
	// while keeping the full modelName for $0 pricing in PriceTable.
	wireModel := stripLocalPrefix(modelName)

	sysPrompt := defaultSystemPrompt
	maskCfg := a.Mask
	var tempPtr *float64
	maxTokens := 0
	maxConsecutiveFails := 0

	if isSys1 {
		sysPrompt = sys1.ACISystemPrompt
		z := 0.0
		tempPtr = &z
		maxTokens = sys1.DefaultToolMaxTokens
		maskCfg = MaskConfig{
			KeepRecentToolOutputs: 2,
			ThresholdChars:        320,
		}
		maxConsecutiveFails = 2
	}
	if spec.SystemAppend != "" {
		sysPrompt += "\n\n" + spec.SystemAppend
	}
	// Auto-load vendor-neutral AGENTS.md (up to 2 KB) into the static prefix once (never mid-run).
	if !isSys1 {
		if agentsDoc := loadAgentsMD(spec.Workdir); agentsDoc != "" {
			sysPrompt += "\n\nProject Instructions (AGENTS.md):\n" + agentsDoc
		}
	}
	// Disable verbose chain-of-thought by default on local Qwen3 models for fast System-1 tool calls.
	var thinkFlag *bool
	var reasoningEffort string
	if isLocalModel(modelName) && strings.Contains(strings.ToLower(wireModel), "qwen3") {
		f := false
		thinkFlag = &f
		reasoningEffort = "none"
		sysPrompt += "\n/no_think"
	}

	// Append-only history keeps index 0..1 immutable for maximum KV/prefix-cache reuse.
	history := []ChatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: spec.Prompt},
	}

	exec := &ToolExecutor{
		Workdir:     spec.Workdir,
		Permissions: spec.Permissions,
	}
	tools := ACITools()
	detector := NewLoopDetector(3)
	maxSteps := a.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 20
	}
	if v := spec.Env["HARNESS_MAX_STEPS"]; v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxSteps = n
		}
	}

	compactCfg := DefaultCompactConfig()
	if isSys1 {
		compactCfg = CompactConfig{TriggerChars: 14000, KeepTail: 4}
	}

	var lastText string
	consecutiveFails := 0
	for step := 1; step <= maxSteps; step++ {
		if ctx.Err() != nil {
			return adapter.RunOutcome{Status: "cancelled", FinalText: lastText, Error: ctx.Err().Error()}
		}

		// KV-cache-safe append-only compaction: keep earlier turns untouched (preserving 85-95%
		// KV-cache prefix hits) until crossing TriggerChars, then perform one clean checkpoint.
		if compactedHist, didCompact, _ := CompactHistory(history, spec.Workdir, spec.RunID, step, compactCfg); didCompact {
			history = compactedHist
		}

		// Local MyHarness-Sys1-1.7B-GRPO was trained on deterministic observation masking;
		// cloud / large-context models stay strictly append-only until CompactHistory fires
		// so KV-cache prefixes stay 100% intact.
		reqMessages := history
		if isSys1 {
			reqMessages, _ = MaskObservations(history, maskCfg)
		}

		resp, rawBody, err := a.callCompletion(ctx, baseURL, apiKey, chatRequest{
			Model:           wireModel,
			Messages:        reqMessages,
			Tools:           tools,
			Temperature:     tempPtr,
			MaxTokens:       maxTokens,
			PromptCacheKey:  spec.RunID,
			Think:           thinkFlag,
			ReasoningEffort: reasoningEffort,
		})
		if err != nil {
			if ctx.Err() != nil {
				return adapter.RunOutcome{Status: "cancelled", FinalText: lastText, Error: ctx.Err().Error()}
			}
			return adapter.RunOutcome{Status: "failed", FinalText: lastText, Error: err.Error()}
		}

		// Record usage immediately so BudgetEnforcer can halt between steps.
		if resp.Usage != nil {
			var cachedTok, reasonTok int64
			if resp.Usage.PromptTokensDetails != nil {
				cachedTok = resp.Usage.PromptTokensDetails.CachedTokens
			}
			if resp.Usage.CompletionTokensDetails != nil {
				reasonTok = resp.Usage.CompletionTokensDetails.ReasoningTokens
			}
			priced := a.Prices.Price(modelName, resp.Usage.PromptTokens, cachedTok, resp.Usage.CompletionTokens, reasonTok)
			usageEv, _ := events.NewEvent(spec.RunID, events.KindUsage, "", fmt.Sprintf("step-%d", step), events.UsagePayload{
				Model:             modelName,
				InputTokens:       resp.Usage.PromptTokens,
				CachedInputTokens: cachedTok,
				OutputTokens:      resp.Usage.CompletionTokens,
				ReasoningTokens:   reasonTok,
				CostUSD:           priced.CostUSD,
				CacheSavingsUSD:   priced.CacheSavingsUSD,
				Estimated:         priced.Estimated,
			})
			_ = sink.Emit(usageEv, rawBody)
			if ctx.Err() != nil {
				return adapter.RunOutcome{Status: "cancelled", FinalText: lastText, Error: ctx.Err().Error()}
			}
		} else {
			_ = sink.EmitRaw(rawBody)
		}

		if len(resp.Choices) == 0 {
			return adapter.RunOutcome{Status: "failed", FinalText: lastText, Error: "model returned no choices"}
		}

		msg := resp.Choices[0].Message
		// Defensive fallback: if a local server puts <tool_call>{...}</tool_call> in content
		// or reasoning_content instead of OpenAI tool_calls, extract them cleanly.
		if len(msg.ToolCalls) == 0 {
			if extracted := parseInlineToolCalls(msg.Content + "\n" + msg.ReasoningContent); len(extracted) > 0 {
				msg.ToolCalls = extracted
				msg.Content = ""
				msg.ReasoningContent = ""
			} else if strings.TrimSpace(msg.Content) == "" && strings.TrimSpace(msg.ReasoningContent) != "" {
				msg.Content = strings.TrimSpace(msg.ReasoningContent)
				msg.ReasoningContent = ""
			}
		}
		if strings.TrimSpace(msg.Content) != "" {
			lastText = msg.Content
			ev, _ := events.NewEvent(spec.RunID, events.KindMsgFinal, "", fmt.Sprintf("step-%d", step), events.MsgPayload{
				Role: "assistant",
				Text: msg.Content,
			})
			_ = sink.Emit(ev, nil)
		}

		history = append(history, msg)

		// No tool calls -> model finished naturally.
		if len(msg.ToolCalls) == 0 {
			return adapter.RunOutcome{Status: "completed", FinalText: lastText}
		}

		// Execute requested tool calls.
		for _, tc := range msg.ToolCalls {
			if ctx.Err() != nil {
				return adapter.RunOutcome{Status: "cancelled", FinalText: lastText, Error: ctx.Err().Error()}
			}
			callID := tc.ID
			if callID == "" {
				callID = fmt.Sprintf("call_%d_%s", step, tc.Function.Name)
			}

			cmdPreview := extractNativePreview(tc.Function.Name, tc.Function.Arguments)
			callEv, _ := events.NewEvent(spec.RunID, events.KindToolCall, "", callID, events.ToolCallPayload{
				CallID:  callID,
				Name:    tc.Function.Name,
				Args:    json.RawMessage(tc.Function.Arguments),
				Command: cmdPreview,
			})
			_ = sink.Emit(callEv, nil)

			if detector.Observe(tc.Function.Name, tc.Function.Arguments) {
				hint := "error: repeated identical tool call detected 3 times in a row — change your arguments or approach, or call submit()."
				resEv, _ := events.NewEvent(spec.RunID, events.KindToolResult, callID, callID, events.ToolResultPayload{
					CallID: callID,
					Name:   tc.Function.Name,
					Output: hint,
					Status: "failed",
				})
				_ = sink.Emit(resEv, nil)
				history = append(history, ChatMessage{
					Role:       "tool",
					ToolCallID: callID,
					Name:       tc.Function.Name,
					Content:    hint,
				})
				continue
			}

			res := exec.Execute(ctx, tc.Function.Name, tc.Function.Arguments)
			resEv, _ := events.NewEvent(spec.RunID, events.KindToolResult, callID, callID, events.ToolResultPayload{
				CallID:   callID,
				Name:     tc.Function.Name,
				Output:   res.Output,
				ExitCode: res.ExitCode,
				Status:   res.Status,
				Files:    res.Files,
			})
			_ = sink.Emit(resEv, nil)

			if res.Submitted {
				final := res.Summary
				if final == "" {
					final = lastText
				}
				if final != "" && final != lastText {
					ev, _ := events.NewEvent(spec.RunID, events.KindMsgFinal, callID, callID, events.MsgPayload{
						Role: "assistant",
						Text: final,
					})
					_ = sink.Emit(ev, nil)
				}
				return adapter.RunOutcome{Status: "completed", FinalText: final}
			}

			if res.Status == "failed" {
				consecutiveFails++
				if maxConsecutiveFails > 0 && consecutiveFails >= maxConsecutiveFails {
					return adapter.RunOutcome{
						Status:    "failed",
						FinalText: lastText,
						Error:     fmt.Sprintf("aborted after %d consecutive tool failures (last: %s)", consecutiveFails, res.Output),
					}
				}
			} else {
				consecutiveFails = 0
			}

			toolContent := res.Output
			if detector.ObserveError(res.Status, res.Output) {
				toolContent += "\n\n[DOOM LOOP INTERVENTION] The same failure repeated 3 times. Stop repeating this approach, inspect the root cause with view(), or call submit() explaining the blocker."
			}
			history = append(history, ChatMessage{
				Role:       "tool",
				ToolCallID: callID,
				Name:       tc.Function.Name,
				Content:    toolContent,
			})
		}
	}

	return adapter.RunOutcome{
		Status:    "failed",
		FinalText: lastText,
		Error:     fmt.Sprintf("step cap reached (%d steps) without submit()", maxSteps),
	}
}

func (a *Adapter) callCompletion(ctx context.Context, baseURL, apiKey string, reqBody chatRequest) (*chatResponse, []byte, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, nil, err
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := a.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, raw, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, endpoint, strings.TrimSpace(string(raw)))
	}
	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, raw, fmt.Errorf("decode chat completion response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, raw, fmt.Errorf("model error: %s", parsed.Error.Message)
	}
	return &parsed, raw, nil
}

func loadAgentsMD(workdir string) string {
	if workdir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(workdir, "AGENTS.md"))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 2048 {
		s = s[:2045] + "..."
	}
	return s
}

func isLocalModel(model string) bool {
	m := strings.ToLower(model)
	for _, p := range []string{"ollama/", "local/", "mlx/", "llama/"} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

func stripLocalPrefix(model string) string {
	for _, p := range []string{"ollama/", "local/", "mlx/", "llama/"} {
		if strings.HasPrefix(strings.ToLower(model), p) {
			return model[len(p):]
		}
	}
	return model
}

// parseInlineToolCalls extracts Qwen/Hermes-style <tool_call>{"name":...,"arguments":...}</tool_call>
// blocks when a local inference server returns them in text/reasoning_content instead of tool_calls.
func parseInlineToolCalls(text string) []ToolCall {
	const openTag = "<tool_call>"
	const closeTag = "</tool_call>"
	var out []ToolCall
	rem := text
	idx := 0
	for {
		s := strings.Index(rem, openTag)
		if s < 0 {
			break
		}
		rem = rem[s+len(openTag):]
		e := strings.Index(rem, closeTag)
		if e < 0 {
			break
		}
		block := strings.TrimSpace(rem[:e])
		rem = rem[e+len(closeTag):]

		var raw struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal([]byte(block), &raw); err != nil || raw.Name == "" {
			continue
		}
		argsStr := string(raw.Arguments)
		// If arguments was a JSON-encoded string, unwrap it.
		var unwrapped string
		if json.Unmarshal(raw.Arguments, &unwrapped) == nil && strings.HasPrefix(strings.TrimSpace(unwrapped), "{") {
			argsStr = unwrapped
		}
		idx++
		out = append(out, ToolCall{
			ID:   fmt.Sprintf("inline_tc_%d", idx),
			Type: "function",
			Function: ToolCallFunction{
				Name:      raw.Name,
				Arguments: argsStr,
			},
		})
	}
	return out
}

func extractNativePreview(name, rawArgs string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &m); err != nil {
		return ""
	}
	for _, k := range []string{"command", "path", "pattern", "summary"} {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

type runHandle struct {
	cancel context.CancelFunc
	done   chan adapter.RunOutcome
	mu     sync.Mutex
}

func (h *runHandle) Interrupt() error        { h.cancel(); return nil }
func (h *runHandle) Kill() error             { h.cancel(); return nil }
func (h *runHandle) ResumeHandle() string    { return "" }
func (h *runHandle) Wait() adapter.RunOutcome { return <-h.done }
