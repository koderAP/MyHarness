package export

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/myharness/harness/internal/adapter/native"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

// Options controls which runs are exported to SFT JSONL and how observations are formatted.
type Options struct {
	RunID         string // optional: export only a single run
	StatusFilter  string // e.g. "completed" (empty = all non-running runs with events)
	ApplyMasking  bool   // apply deterministic observation masking to older bulky tool outputs
	KeepRecent    int    // number of recent tool outputs kept verbatim when ApplyMasking=true
	MaskThreshold int    // char threshold for masking
}

// SFTRecord is one OpenAI/MLX-compatible multi-turn tool-calling training example.
type SFTRecord struct {
	Messages []native.ChatMessage `json:"messages"`
	Tools    []native.ToolSpec    `json:"tools"`
	Metadata SFTMetadata          `json:"metadata"`
}

// SFTMetadata preserves provenance for filtering and curriculum weighting.
type SFTMetadata struct {
	RunID             string  `json:"run_id"`
	Backend           string  `json:"backend"`
	Model             string  `json:"model"`
	Status            string  `json:"status"`
	CostUSD           float64 `json:"cost_usd"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	MaskedChars       int     `json:"masked_chars,omitempty"`
}

const sftSystemPrompt = `You are a concise, disciplined coding agent running inside MyHarness.
You have 5 tools: view, search, edit, run, submit.
Inspect files before editing, verify changes with run(), and call submit() when finished.`

// ExportSFT writes matching runs from st as OpenAI/MLX-LM tool-calling JSONL records to w.
// Returns the number of exported trajectories.
func ExportSFT(ctx context.Context, st *store.Store, w io.Writer, opts Options) (int, error) {
	var runs []store.RunSummary
	if opts.RunID != "" {
		r, err := st.GetRun(ctx, opts.RunID)
		if err != nil {
			return 0, err
		}
		if r == nil {
			return 0, fmt.Errorf("run %q not found", opts.RunID)
		}
		runs = []store.RunSummary{*r}
	} else {
		var err error
		runs, err = st.ListRuns(ctx, 500)
		if err != nil {
			return 0, err
		}
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	tools := native.ACITools()
	exported := 0

	for _, run := range runs {
		if opts.StatusFilter != "" && run.Status != opts.StatusFilter {
			continue
		}
		evs, err := st.ListEvents(ctx, run.RunID, 0)
		if err != nil {
			return exported, err
		}
		msgs := buildMessagesFromEvents(run, evs)
		// Need at least system + user + one assistant turn to be a valid training sample.
		if len(msgs) < 3 {
			continue
		}

		maskedChars := 0
		if opts.ApplyMasking {
			msgs, maskedChars = native.MaskObservations(msgs, native.MaskConfig{
				KeepRecentToolOutputs: opts.KeepRecent,
				ThresholdChars:        opts.MaskThreshold,
			})
		}

		rec := SFTRecord{
			Messages: msgs,
			Tools:    tools,
			Metadata: SFTMetadata{
				RunID:             run.RunID,
				Backend:           run.Backend,
				Model:             run.Model,
				Status:            run.Status,
				CostUSD:           run.CostUSD,
				InputTokens:       run.InputTokens,
				CachedInputTokens: run.CachedInputTokens,
				OutputTokens:      run.OutputTokens,
				MaskedChars:       maskedChars,
			},
		}
		if err := enc.Encode(rec); err != nil {
			return exported, err
		}
		exported++
	}
	return exported, nil
}

func buildMessagesFromEvents(run store.RunSummary, evs []events.Event) []native.ChatMessage {
	msgs := []native.ChatMessage{
		{Role: "system", Content: sftSystemPrompt},
		{Role: "user", Content: run.Prompt},
	}

	for _, ev := range evs {
		switch ev.Kind {
		case events.KindToolCall:
			var tc events.ToolCallPayload
			if json.Unmarshal(ev.Payload, &tc) != nil {
				continue
			}
			toolName, argsJSON := mapToACITool(tc)
			callID := tc.CallID
			if callID == "" {
				callID = fmt.Sprintf("call_%d", ev.Seq)
			}
			msgs = append(msgs, native.ChatMessage{
				Role: "assistant",
				ToolCalls: []native.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: native.ToolCallFunction{
						Name:      toolName,
						Arguments: argsJSON,
					},
				}},
			})

		case events.KindToolResult:
			var tr events.ToolResultPayload
			if json.Unmarshal(ev.Payload, &tr) != nil {
				continue
			}
			callID := tr.CallID
			if callID == "" {
				callID = ev.Causation
			}
			if callID == "" {
				continue
			}
			content := tr.Output
			if content == "" && len(tr.Files) > 0 {
				content = fmt.Sprintf("edited files: %s", strings.Join(tr.Files, ", "))
			}
			if content == "" {
				content = "status: " + tr.Status
			}
			msgs = append(msgs, native.ChatMessage{
				Role:       "tool",
				ToolCallID: callID,
				Name:       normalizeToolName(tr.Name),
				Content:    content,
			})

		case events.KindMsgFinal:
			var mp events.MsgPayload
			if json.Unmarshal(ev.Payload, &mp) != nil || strings.TrimSpace(mp.Text) == "" {
				continue
			}
			msgs = append(msgs, native.ChatMessage{
				Role:    "assistant",
				Content: mp.Text,
			})
		}
	}
	return msgs
}

func normalizeToolName(name string) string {
	switch strings.ToLower(name) {
	case "shell", "bash":
		return "run"
	case "read":
		return "view"
	case "grep", "ripgrep":
		return "search"
	case "write", "file_change":
		return "edit"
	default:
		return strings.ToLower(name)
	}
}

func mapToACITool(tc events.ToolCallPayload) (string, string) {
	name := normalizeToolName(tc.Name)
	if len(tc.Args) > 0 && json.Valid(tc.Args) {
		return name, string(tc.Args)
	}
	if name == "run" && tc.Command != "" {
		b, _ := json.Marshal(map[string]string{"command": tc.Command})
		return "run", string(b)
	}
	b, _ := json.Marshal(map[string]string{"command": tc.Command})
	return name, string(b)
}
