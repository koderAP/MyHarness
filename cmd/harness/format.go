package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/myharness/harness/internal/attach"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

const (
	ansiReset  = "\033[0m"
	ansiDim    = "\033[2m"
	ansiBold   = "\033[1m"
	ansiRed    = "\033[31m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiBlue   = "\033[34m"
	ansiCyan   = "\033[36m"
)

func useColor() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func paint(color bool, code, s string) string {
	if !color || code == "" {
		return s
	}
	return code + s + ansiReset
}

// shortPath strips workspace or worktree prefixes for clean, readable file paths.
func shortPath(p, workdir string) string {
	if p == "" {
		return ""
	}
	if workdir != "" {
		if rel, err := filepath.Rel(workdir, p); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	// Also strip `.harness/worktrees/<run-id>/` if workdir wasn't passed.
	const marker = "/.harness/worktrees/"
	if idx := strings.Index(p, marker); idx >= 0 {
		rest := p[idx+len(marker):]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash+1:]
		}
	}
	return p
}

// cleanShellCmd removes shell wrapper noise like `/bin/zsh -lc '...'` and collapses newlines.
func cleanShellCmd(cmd string) string {
	s := strings.TrimSpace(cmd)
	for _, prefix := range []string{"/bin/zsh -lc ", "/bin/bash -lc ", "zsh -lc ", "bash -lc ", "sh -c "} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
			if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
				s = s[1 : len(s)-1]
			}
			break
		}
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			cleaned = append(cleaned, l)
		}
	}
	s = strings.Join(cleaned, " ; ")
	if len(s) > 92 {
		s = s[:89] + "..."
	}
	return s
}

func formatCompactTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000.0)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// formatEventLine renders a single canonical event as a concise, uncluttered terminal line.
// Returns ("", false) for low-value redundant lines when compact=true.
func formatEventLine(ev events.Event, workdir string, color, compact bool) (string, bool) {
	ts := paint(color, ansiDim, time.Unix(0, ev.TsNs).Format("15:04:05"))

	switch ev.Kind {
	case events.KindRunStarted:
		var p events.RunStartedPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			meta := p.Backend
			if p.Model != "" {
				meta += " / " + p.Model
			}
			if p.MaxUSD > 0 {
				meta += fmt.Sprintf("  cap=$%.2f", p.MaxUSD)
			}
			if p.Branch != "" {
				meta += "  branch=" + p.Branch
			}
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiCyan, "▶ start "), meta), true
		}

	case events.KindMsgDelta:
		var p events.MsgPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			if compact && p.Role == "system" && strings.Contains(p.Text, "thread started") {
				return "", false
			}
			txt := oneLine(p.Text, 100)
			if p.Role == "reasoning" {
				return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiDim, "· think "), paint(color, ansiDim, txt)), true
			}
			if strings.HasPrefix(p.Text, "error:") {
				return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiRed, "✗ error "), txt), true
			}
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiDim, "· "+p.Role), txt), true
		}

	case events.KindMsgFinal:
		var p events.MsgPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiBlue, "◆ agent "), oneLine(p.Text, 110)), true
		}

	case events.KindToolCall:
		var p events.ToolCallPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			detail := cleanShellCmd(p.Command)
			if detail == "" && len(p.Args) > 0 {
				detail = oneLine(string(p.Args), 88)
			}
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiCyan, "⚙ "+padRight(p.Name, 6)), detail), true
		}

	case events.KindToolResult:
		var p events.ToolResultPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			if len(p.Files) > 0 {
				rel := make([]string, 0, len(p.Files))
				for _, f := range p.Files {
					rel = append(rel, shortPath(f, workdir))
				}
				return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiGreen, "✎ edit  "), strings.Join(rel, ", ")), true
			}
			if p.Status == "failed" || (p.ExitCode != nil && *p.ExitCode != 0) {
				code := ""
				if p.ExitCode != nil {
					code = fmt.Sprintf(" (exit %d)", *p.ExitCode)
				}
				return fmt.Sprintf("%s  %s  %s%s", ts, paint(color, ansiRed, "✗ "+padRight(p.Name, 6)), p.Status, code), true
			}
			if compact {
				return "", false
			}
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiDim, "✓ "+padRight(p.Name, 6)), p.Status), true
		}

	case events.KindUsage:
		var p events.UsagePayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			hit := 0.0
			if p.InputTokens > 0 {
				hit = 100.0 * float64(p.CachedInputTokens) / float64(p.InputTokens)
			}
			line := fmt.Sprintf("%s  in=%s (%.0f%% cached)  out=%s  cost=$%.4f  saved=$%.4f",
				p.Model, formatCompactTokens(p.InputTokens), hit,
				formatCompactTokens(p.OutputTokens), p.CostUSD, p.CacheSavingsUSD)
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiYellow, "$ usage "), line), true
		}

	case events.KindCheckpoint:
		var p events.CheckpointPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			ref := p.GitRef
			if ref == "" && len(p.GitSHA) >= 8 {
				ref = p.GitSHA[:8]
			}
			return fmt.Sprintf("%s  %s  %s", ts, paint(color, ansiDim, "⚑ saved "), ref), true
		}

	case events.KindRunEnded:
		var p events.RunEndedPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			icon := paint(color, ansiGreen, "✓ done  ")
			if p.Status != "completed" {
				icon = paint(color, ansiRed, "✗ ended ")
			}
			msg := fmt.Sprintf("status=%s  cost=$%.4f", p.Status, p.TotalCostUSD)
			if p.Error != "" {
				msg += "  — " + oneLine(p.Error, 90)
			}
			return fmt.Sprintf("%s  %s  %s", ts, icon, msg), true
		}
	}

	return fmt.Sprintf("%s  %-8s  %s", ts, ev.Kind, oneLine(string(ev.Payload), 100)), true
}

func oneLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen && maxLen > 3 {
		return s[:maxLen-3] + "..."
	}
	return s
}

func padRight(s string, n int) string {
	if len(s) >= n {
		return s[:n]
	}
	return s + strings.Repeat(" ", n-len(s))
}

// printFinalAnswer prints the assistant's final message from SQLite cleanly above the run stats.
func extractFinalAnswer(st *store.Store, runID string) string {
	if st == nil || runID == "" {
		return ""
	}
	evs, err := st.ListEvents(context.Background(), runID, 0)
	if err != nil {
		return ""
	}
	var last string
	for _, ev := range evs {
		if ev.Kind == events.KindMsgFinal {
			var mp events.MsgPayload
			if json.Unmarshal(ev.Payload, &mp) == nil && strings.TrimSpace(mp.Text) != "" {
				last = strings.TrimSpace(mp.Text)
			}
		}
	}
	return last
}

func printFinalAnswer(st *store.Store, runID string) {
	last := extractFinalAnswer(st, runID)
	if last == "" {
		return
	}
	c := useColor()
	fmt.Printf("\n%s %s\n", paint(c, ansiBold+ansiBlue, "◆"), last)
}

func printAttachedItems(items []attach.Item) {
	if len(items) == 0 {
		return
	}
	c := useColor()
	var parts []string
	usedBasicPDF := false
	for _, it := range items {
		desc := it.Kind
		if it.Engine != "" && it.Engine != "native" {
			desc += " via " + it.Engine
		}
		if it.Engine == "pdftotext" {
			usedBasicPDF = true
		}
		if it.Chars > 0 {
			parts = append(parts, fmt.Sprintf("@%s (%s, %s chars)", it.DisplayPath, desc, formatCompactTokens(int64(it.Chars))))
		} else {
			parts = append(parts, fmt.Sprintf("@%s (%s)", it.DisplayPath, desc))
		}
	}
	fmt.Printf("%s  %s\n", paint(c, ansiGreen, "📎 attached"), strings.Join(parts, ", "))
	if usedBasicPDF {
		fmt.Printf("  %s\n", paint(c, ansiDim, "tip: install `uv tool install docling` or `ollama pull glm-ocr` for SOTA layout/table/formula OCR"))
	}
}

func printRunDetail(r *store.RunSummary) {
	if r == nil {
		return
	}
	c := useColor()
	hitPct := 0.0
	if r.InputTokens > 0 {
		hitPct = 100.0 * float64(r.CachedInputTokens) / float64(r.InputTokens)
	}
	statusCol := ansiGreen
	switch r.Status {
	case "failed", "budget_exceeded", "cancelled":
		statusCol = ansiRed
	case "running", "interrupted":
		statusCol = ansiYellow
	}

	fmt.Println()
	fmt.Printf("%s %s  [%s]\n",
		paint(c, ansiBold, r.RunID),
		paint(c, ansiDim, fmt.Sprintf("(%s / %s)", r.Backend, r.Model)),
		paint(c, statusCol, r.Status))
	if r.Branch != "" {
		fmt.Printf("  %s %s\n", paint(c, ansiDim, "Branch: "), r.Branch)
	}
	if r.ResumeHandle != "" {
		fmt.Printf("  %s %s\n", paint(c, ansiDim, "Resume: "), r.ResumeHandle)
	}
	fmt.Printf("  %s in=%s  cached=%s (%.1f%% hit)  out=%s\n",
		paint(c, ansiDim, "Tokens: "),
		formatCompactTokens(r.InputTokens),
		formatCompactTokens(r.CachedInputTokens),
		hitPct,
		formatCompactTokens(r.OutputTokens))
	fmt.Printf("  %s %s  %s\n",
		paint(c, ansiDim, "Cost:   "),
		paint(c, ansiYellow, fmt.Sprintf("$%.4f", r.CostUSD)),
		paint(c, ansiGreen, fmt.Sprintf("(cache saved $%.4f)", r.CacheSavingsUSD)))
	if r.ErrorMsg != "" {
		fmt.Printf("  %s %s\n", paint(c, ansiRed, "Error:  "), r.ErrorMsg)
	}
}
