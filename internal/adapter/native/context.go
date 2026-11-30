package native

import (
	"fmt"
	"strings"
)

// ChatMessage is an OpenAI-compatible chat message.
type ChatMessage struct {
	Role             string     `json:"role"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Name             string     `json:"name,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
}

// ToolCall represents a single model-requested function invocation.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// MaskConfig tunes deterministic observation masking for token reduction.
type MaskConfig struct {
	KeepRecentToolOutputs int // number of newest tool outputs to keep verbatim (default 4)
	ThresholdChars        int // mask older tool outputs larger than this many chars (default 320)
}

// MaskObservations returns a copy of history where older, bulky tool observations
// are deterministically replaced with a compact placeholder, while keeping the
// system prompt, initial user prompt, and newest tool results intact.
// Returns the masked message slice and total characters elided.
func MaskObservations(history []ChatMessage, cfg MaskConfig) ([]ChatMessage, int) {
	if cfg.KeepRecentToolOutputs <= 0 {
		cfg.KeepRecentToolOutputs = 4
	}
	if cfg.ThresholdChars <= 0 {
		cfg.ThresholdChars = 320
	}

	// Find indices of all tool result messages.
	var toolIdxs []int
	for i, m := range history {
		if m.Role == "tool" {
			toolIdxs = append(toolIdxs, i)
		}
	}

	out := make([]ChatMessage, len(history))
	copy(out, history)

	if len(toolIdxs) <= cfg.KeepRecentToolOutputs {
		return out, 0
	}

	cutoff := len(toolIdxs) - cfg.KeepRecentToolOutputs
	savedChars := 0
	for _, idx := range toolIdxs[:cutoff] {
		orig := out[idx].Content
		if len(orig) <= cfg.ThresholdChars {
			continue
		}
		lineCount := strings.Count(orig, "\n") + 1
		preview := firstLinePreview(orig, 80)
		placeholder := fmt.Sprintf("[observation masked: %d lines from %s; preview: %s]",
			lineCount, out[idx].Name, preview)
		savedChars += len(orig) - len(placeholder)
		out[idx].Content = placeholder
	}
	return out, savedChars
}

func firstLinePreview(s string, maxLen int) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > maxLen && maxLen > 3 {
				return line[:maxLen-3] + "..."
			}
			return line
		}
	}
	return "(empty)"
}

// LoopDetector catches both identical repeated tool calls AND semantic doom loops
// (the same error signature repeating across consecutive turns).
type LoopDetector struct {
	lastKey   string
	streak    int
	lastErr   string
	errStreak int
	limit     int
}

func NewLoopDetector(limit int) *LoopDetector {
	if limit <= 0 {
		limit = 3
	}
	return &LoopDetector{limit: limit}
}

// Observe returns true if the exact same (tool, args) has been called `limit` consecutive times.
func (d *LoopDetector) Observe(name, args string) bool {
	key := name + "|" + args
	if key == d.lastKey {
		d.streak++
	} else {
		d.lastKey = key
		d.streak = 1
	}
	return d.streak >= d.limit
}

// ObserveError tracks repeated identical failure signatures (semantic doom loop).
// Returns true when the same error repeats `limit` consecutive times.
func (d *LoopDetector) ObserveError(status, output string) bool {
	if status != "failed" {
		d.lastErr = ""
		d.errStreak = 0
		return false
	}
	sig := firstLinePreview(output, 100)
	if sig == d.lastErr {
		d.errStreak++
	} else {
		d.lastErr = sig
		d.errStreak = 1
	}
	return d.errStreak >= d.limit
}
