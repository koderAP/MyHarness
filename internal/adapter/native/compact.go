package native

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CompactConfig controls KV-cache-safe append-only compaction.
// Unlike per-turn in-place masking (which breaks KV-cache prefixes on every step),
// history stays strictly append-only until crossing TriggerChars, at which point
// a single compaction checkpoint spills raw turns to disk and summarizes them once.
type CompactConfig struct {
	TriggerChars int // total chars across messages before compacting (default 28000; 16000 for 8K Sys1)
	KeepTail     int // number of recent messages to keep verbatim after compaction (default 4)
}

// DefaultCompactConfig returns KV-cache-friendly defaults for cloud / large-context models.
func DefaultCompactConfig() CompactConfig {
	return CompactConfig{
		TriggerChars: 28000,
		KeepTail:     4,
	}
}

// HistoryChars computes total character length across all messages in history.
func HistoryChars(history []ChatMessage) int {
	total := 0
	for _, m := range history {
		total += len(m.Content)
		for _, tc := range m.ToolCalls {
			total += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return total
}

// CompactHistory performs a single KV-cache-safe compaction checkpoint when history exceeds
// cfg.TriggerChars. It keeps history[0..1] (static system + user prompt) and the last cfg.KeepTail
// messages verbatim, spills evicted messages to `.harness/compactions/<runID>-step<step>.jsonl`,
// and inserts one compact structured summary block.
// Returns (newHistory, compacted, spillPath).
func CompactHistory(history []ChatMessage, workdir, runID string, step int, cfg CompactConfig) ([]ChatMessage, bool, string) {
	if cfg.TriggerChars <= 0 {
		cfg.TriggerChars = 28000
	}
	if cfg.KeepTail <= 0 {
		cfg.KeepTail = 4
	}
	if len(history) <= 2+cfg.KeepTail+2 || HistoryChars(history) < cfg.TriggerChars {
		return history, false, ""
	}

	splitEnd := len(history) - cfg.KeepTail
	// Avoid splitting right between an assistant tool_call and its tool result(s).
	for splitEnd > 2 && history[splitEnd].Role == "tool" {
		splitEnd--
	}
	if splitEnd <= 3 {
		return history, false, ""
	}

	evicted := history[2:splitEnd]

	// Spill full raw evicted turns to disk (filesystem as external memory).
	var spillPath string
	if workdir != "" && runID != "" {
		dir := filepath.Join(workdir, ".harness", "compactions")
		if os.MkdirAll(dir, 0o755) == nil {
			p := filepath.Join(dir, fmt.Sprintf("%s-step%d.jsonl", runID, step))
			var buf strings.Builder
			for _, m := range evicted {
				if raw, err := json.Marshal(m); err == nil {
					buf.Write(raw)
					buf.WriteByte('\n')
				}
			}
			if os.WriteFile(p, []byte(buf.String()), 0o644) == nil {
				spillPath = p
			}
		}
	}

	summary := summarizeEvictedTurns(evicted, spillPath)
	out := make([]ChatMessage, 0, 2+1+len(history[splitEnd:]))
	out = append(out, history[0], history[1])
	out = append(out, ChatMessage{
		Role:    "user",
		Content: summary,
	})
	out = append(out, history[splitEnd:]...)
	return out, true, spillPath
}

func summarizeEvictedTurns(evicted []ChatMessage, spillPath string) string {
	var toolsRun []string
	var lastErrors []string
	var notes []string

	for _, m := range evicted {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				arg := tc.Function.Arguments
				if len(arg) > 80 {
					arg = arg[:80] + "..."
				}
				toolsRun = append(toolsRun, fmt.Sprintf("%s(%s)", tc.Function.Name, arg))
			}
			if txt := strings.TrimSpace(m.Content); txt != "" {
				if len(txt) > 160 {
					txt = txt[:160] + "..."
				}
				notes = append(notes, txt)
			}
		} else if m.Role == "tool" {
			lower := strings.ToLower(m.Content)
			if strings.Contains(lower, "error") || strings.Contains(lower, "fail") || strings.Contains(lower, "panic") {
				first := strings.TrimSpace(strings.Split(m.Content, "\n")[0])
				if len(first) > 140 {
					first = first[:140] + "..."
				}
				lastErrors = append(lastErrors, first)
			}
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "<compaction_checkpoint evicted_messages=%d>\n", len(evicted))
	if len(toolsRun) > 0 {
		if len(toolsRun) > 12 {
			toolsRun = toolsRun[len(toolsRun)-12:]
		}
		sb.WriteString("Recent tool calls:\n")
		for _, t := range toolsRun {
			sb.WriteString("  - " + t + "\n")
		}
	}
	if len(lastErrors) > 0 {
		if len(lastErrors) > 5 {
			lastErrors = lastErrors[len(lastErrors)-5:]
		}
		sb.WriteString("Errors observed:\n")
		for _, e := range lastErrors {
			sb.WriteString("  - " + e + "\n")
		}
	}
	if len(notes) > 0 {
		sb.WriteString("Last assistant note: " + notes[len(notes)-1] + "\n")
	}
	if spillPath != "" {
		fmt.Fprintf(&sb, "Full evicted history spilled to: %s\n", spillPath)
	}
	sb.WriteString("</compaction_checkpoint>")
	return sb.String()
}
