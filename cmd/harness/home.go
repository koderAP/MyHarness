package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/sys1"
)

const appVersion = "v0.1.0"

// cmdHome renders the sleek MyHarness terminal Home Page and starts the interactive REPL
// when stdin is a terminal.
func cmdHome(ws, dbPath, sockPath string) error {
	c := useColor()
	ensureLayaRouter()
	renderHomeBanner(ws, dbPath, sockPath, c)

	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		// Non-interactive stdin (e.g. piped preview): render home card and exit cleanly.
		return nil
	}

	// Interactive REPL state
	mode := "code"
	backend := "route" // "route" = 3-tier Sys1 -> cheap -> frontier; or "native"|"codex"|"claude"|"cursor"
	maxUSD := 0.35
	sess := &replSession{} // persists multi-turn context & defaults to live workspace (--no-worktree)
	var history []string

	for {
		fmt.Println()
		badge := fmt.Sprintf("%s · %s · cap $%.2f", backend, mode, maxUSD)
		if len(sess.Turns) > 0 {
			badge += fmt.Sprintf(" · %dt", len(sess.Turns))
		}
		if sess.UseWorktree {
			badge += " · worktree"
		}
		rawLine, ok := readBoxedInput(ws, badge, history, c)
		if !ok {
			fmt.Println(paint(c, ansiDim, "Goodbye."))
			return nil
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		history = append(history, line)

		// Accept natural bare REPL commands (exit, quit, clear, help) without requiring a leading '/'.
		switch strings.ToLower(line) {
		case "exit", "quit", "q":
			fmt.Println(paint(c, ansiDim, "Goodbye."))
			return nil
		case "clear", "cls":
			fmt.Print("\033[H\033[2J")
			renderHomeBanner(ws, dbPath, sockPath, c)
			continue
		case "help":
			printHomeCommands(c)
			continue
		}

		if strings.HasPrefix(line, "/") {
			fields := strings.Fields(line)
			cmd := strings.ToLower(fields[0])
			rest := fields[1:]
			switch cmd {
			case "/quit", "/exit", "/q":
				fmt.Println(paint(c, ansiDim, "Goodbye."))
				return nil
			case "/clear":
				fmt.Print("\033[H\033[2J")
				renderHomeBanner(ws, dbPath, sockPath, c)
			case "/help":
				printHomeCommands(c)
			case "/mode":
				if len(rest) == 1 && isValidMode(rest[0]) {
					mode = strings.ToLower(rest[0])
					fmt.Printf("  %s mode set to %s\n", paint(c, ansiGreen, "✓"), paint(c, ansiBold, mode))
				} else {
					fmt.Println("  usage: /mode code|ask|plan|debug")
				}
			case "/backend":
				if len(rest) == 1 && isValidBackend(rest[0]) {
					backend = strings.ToLower(rest[0])
					fmt.Printf("  %s backend set to %s\n", paint(c, ansiGreen, "✓"), paint(c, ansiBold, backend))
				} else {
					fmt.Println("  usage: /backend route|native|codex|claude|cursor")
				}
			case "/budget":
				if len(rest) == 1 {
					if v, err := strconv.ParseFloat(rest[0], 64); err == nil && v >= 0 {
						maxUSD = v
						fmt.Printf("  %s budget cap set to $%.2f\n", paint(c, ansiGreen, "✓"), maxUSD)
						continue
					}
				}
				fmt.Println("  usage: /budget 0.35")
			case "/new", "/reset":
				sess.Reset()
				fmt.Printf("  %s started a fresh conversation (context cleared)\n", paint(c, ansiGreen, "✓"))
			case "/compact":
				if len(sess.Turns) == 0 {
					fmt.Println("  nothing to compact yet (0 turns in session)")
				} else {
					prevN := len(sess.Turns)
					sess.Compact()
					fmt.Printf("  %s compacted %d turns into 1 clean checkpoint (fresh low-token context)\n", paint(c, ansiGreen, "✓"), prevN)
				}
			case "/resume":
				if len(rest) == 0 {
					printResumableSessions(dbPath, c)
				} else if msg, err := sess.resumeFromStore(dbPath, rest[0]); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				} else {
					fmt.Printf("  %s %s\n", paint(c, ansiGreen, "✓"), msg)
				}
			case "/worktree":
				if len(rest) == 1 && (strings.EqualFold(rest[0], "on") || strings.EqualFold(rest[0], "off")) {
					sess.UseWorktree = strings.EqualFold(rest[0], "on")
					state := "off (editing workspace directly)"
					if sess.UseWorktree {
						state = "on (isolated git worktree per turn)"
					}
					fmt.Printf("  %s worktree mode %s\n", paint(c, ansiGreen, "✓"), state)
				} else {
					fmt.Println("  usage: /worktree on|off")
				}
			case "/status":
				if err := cmdStatus(dbPath, sockPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/cost":
				if err := cmdCost(dbPath, sockPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/credits":
				if err := cmdCredits(dbPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/swarm":
				if len(rest) == 0 {
					fmt.Println("  usage: /swarm <goal>  (e.g. /swarm Harden error handling in internal/store)")
				} else if err := cmdSwarm(ws, dbPath, []string{"--max-usd", fmt.Sprintf("%.2f", maxUSD*3), "--goal", strings.Join(rest, " ")}); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/cache":
				if err := cmdCache(dbPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/diff":
				if err := cmdDiff(dbPath, sockPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/repomap":
				if err := cmdRepoMap(ws, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/verify":
				if err := cmdVerify(ws, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/undo":
				if err := cmdUndo(ws, dbPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/web":
				fmt.Println("  Starting dashboard at http://127.0.0.1:7777 (Ctrl+C to stop)...")
				if err := cmdWeb(dbPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			default:
				fmt.Printf("  unknown command %q (type /help)\n", cmd)
			}
			continue
		}

		// Execute natural-language task prompt directly, preserving multi-turn session context!
		prevRunID := latestRunID(dbPath)
		var runErr error
		if backend == "route" {
			routeArgs := []string{
				"--sys1-router", "--acon", "--repomap",
				"--max-usd", fmt.Sprintf("%.2f", maxUSD),
			}
			if !sess.UseWorktree {
				routeArgs = append(routeArgs, "--no-worktree")
			}
			if mode == "ask" || mode == "plan" {
				routeArgs = append(routeArgs, "--sandbox", "read-only")
			}
			promptToSend := line
			if sess.ResumeHandle != "" && sess.LastBackend != "" {
				routeArgs = append(routeArgs, "--resume-handle", sess.ResumeHandle, "--resume-backend", sess.LastBackend)
			} else if len(sess.Turns) > 0 {
				promptToSend = sess.buildPromptWithHistory(line)
			}
			routeArgs = append(routeArgs, "--prompt", promptToSend)
			runErr = cmdRoute(ws, dbPath, routeArgs)
		} else {
			runArgs := []string{
				"--backend", backend,
				"--mode", mode,
				"--repomap",
				"--max-usd", fmt.Sprintf("%.2f", maxUSD),
			}
			if !sess.UseWorktree {
				runArgs = append(runArgs, "--no-worktree")
			}
			if backend == "native" {
				runArgs = append(runArgs, "--model", sys1.PresetModel)
			}
			promptToSend := line
			if sess.ResumeHandle != "" && sess.LastBackend == backend {
				runArgs = append(runArgs, "--resume-handle", sess.ResumeHandle)
			} else if len(sess.Turns) > 0 {
				promptToSend = sess.buildPromptWithHistory(line)
			}
			runArgs = append(runArgs, "--prompt", promptToSend)
			runErr = cmdRun(ws, dbPath, sockPath, runArgs)
		}
		if runErr != nil {
			fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), runErr)
		} else {
			sess.recordLatestTurn(dbPath, prevRunID, line)
		}
	}
}

func renderHomeBanner(ws, dbPath, sockPath string, c bool) {
	wsName := filepath.Base(ws)
	branch := currentGitBranch(ws)
	if branch != "" {
		wsName = fmt.Sprintf("%s (%s)", wsName, branch)
	}

	sys1Status := paint(c, ansiDim, "○ offline")
	if checkSys1Online() {
		sys1Status = paint(c, ansiGreen, "● online :8080")
	} else if checkLayaOnline() {
		sys1Status = paint(c, ansiGreen, "● ONNX :8081")
	}

	var totalRuns, localRuns int
	var totalSpend, totalSaved float64
	var totalIn, totalCached int64
	if st, err := store.Open(dbPath); err == nil {
		if runs, err := st.ListRuns(context.Background(), 200); err == nil {
			totalRuns = len(runs)
			for _, r := range runs {
				if strings.HasPrefix(r.Model, "local/") || strings.HasPrefix(r.Model, "ollama/") {
					localRuns++
				}
			}
		}
		if rows, err := st.UsageByModel(context.Background(), ""); err == nil {
			for _, m := range rows {
				totalSpend += m.CostUSD
				totalSaved += m.CacheSavingsUSD
				totalIn += m.InputTokens
				totalCached += m.CachedInputTokens
			}
		}
		_ = st.Close()
	}
	hitPct := 0.0
	if totalIn > 0 {
		hitPct = 100.0 * float64(totalCached) / float64(totalIn)
	}

	border := func(s string) string { return paint(c, ansiCyan, s) }
	lbl := func(s string) string { return paint(c, ansiDim, padRight(s, 10)) }
	row := func(leftLabel, leftVal, rightLabel, rightVal string) string {
		inner := fmt.Sprintf("  %s %s  %s %s",
			lbl(leftLabel), padANSI(leftVal, 26),
			lbl(rightLabel), padANSI(rightVal, 19))
		return fmt.Sprintf("%s%s%s", border("│"), padANSI(inner, 72), border("│"))
	}

	titleInner := fmt.Sprintf("  %s  %s   %s",
		paint(c, ansiBold+ansiCyan, "◆ MyHarness"),
		paint(c, ansiDim, appVersion),
		paint(c, ansiDim, "Cost-Aware Coding-Agent Control Plane"))

	fmt.Println()
	fmt.Println(border("╭────────────────────────────────────────────────────────────────────────╮"))
	fmt.Printf("%s%s%s\n", border("│"), padANSI(titleInner, 72), border("│"))
	fmt.Println(border("├────────────────────────────────────────────────────────────────────────┤"))
	fmt.Println(row("Workspace", truncateVisible(wsName, 26), "Sys1 1.7B", sys1Status))
	fmt.Println(row("Activity", fmt.Sprintf("%d runs (%d local $0)", totalRuns, localRuns), "Cache Hit", paint(c, ansiBlue, fmt.Sprintf("%.1f%%", hitPct))))
	fmt.Println(row("Spend", paint(c, ansiYellow, fmt.Sprintf("$%.4f spent", totalSpend)), "Saved", paint(c, ansiGreen, fmt.Sprintf("+$%.4f cached", totalSaved))))
	fmt.Println(border("╰────────────────────────────────────────────────────────────────────────╯"))
	printHomeCommands(c)
}

func printHomeCommands(c bool) {
	fmt.Println()
	fmt.Printf("  %s\n", paint(c, ansiDim, "Type any task to run via 3-tier router (Sys1 $0 → cheap → frontier), or:"))
	fmt.Printf("    %s  %s\n", paint(c, ansiCyan, "/mode code|ask|plan|debug"), paint(c, ansiDim, "switch agent mode"))
	fmt.Printf("    %s  %s\n", paint(c, ansiCyan, "/backend route|native|codex|claude"), paint(c, ansiDim, "switch backend"))
	fmt.Printf("    %s  %s\n", paint(c, ansiCyan, "/budget 0.35"), paint(c, ansiDim, "set hard USD spend cap"))
	fmt.Printf("    %s  %s\n", paint(c, ansiCyan, "/resume [last|id]  /new  /credits  /cost  /status  /web  /quit"), "")
}

func currentGitBranch(ws string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", ws, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func checkSys1Online() bool {
	base := strings.TrimSuffix(sys1.ResolveBaseURL(""), "/v1")
	client := &http.Client{Timeout: 180 * time.Millisecond}
	resp, err := client.Get(base + "/health")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == 200
}

func checkLayaOnline() bool {
	client := &http.Client{Timeout: 120 * time.Millisecond}
	resp, err := client.Get("http://127.0.0.1:8081/health")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == 200
}

// ensureLayaRouter auto-spawns the lightweight Rust ONNX router (`laya-router --port 8081`)
// in the background if installed and not already running, so neural routing works out of the box.
func ensureLayaRouter() {
	if checkLayaOnline() {
		return
	}
	bin, err := exec.LookPath("laya-router")
	if err != nil {
		return
	}
	cmd := exec.Command(bin, "--port", "8081")
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return
	}
	for i := 0; i < 7; i++ {
		if checkLayaOnline() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func isValidMode(m string) bool {
	switch strings.ToLower(m) {
	case "code", "ask", "plan", "debug":
		return true
	}
	return false
}

func isValidBackend(b string) bool {
	switch strings.ToLower(b) {
	case "route", "native", "codex", "claude", "cursor":
		return true
	}
	return false
}

func truncateVisible(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}

// padANSI right-pads a string containing ANSI escape codes to a target visible width.
func padANSI(s string, width int) string {
	vis := visibleLen(s)
	if vis >= width {
		return s
	}
	return s + strings.Repeat(" ", width-vis)
}

func visibleLen(s string) int {
	n := 0
	inEsc := false
	for _, r := range s {
		if inEsc {
			if r == 'm' {
				inEsc = false
			}
			continue
		}
		if r == '\033' {
			inEsc = true
			continue
		}
		n++
	}
	return n
}

type replTurn struct {
	User      string
	Assistant string
}

type replSession struct {
	Turns        []replTurn
	LastBackend  string
	ResumeHandle string
	UseWorktree  bool // false by default in interactive REPL so edits land directly in workspace
}

func (s *replSession) Reset() {
	s.Turns = nil
	s.LastBackend = ""
	s.ResumeHandle = ""
}

// Compact collapses prior turns into a single concise checkpoint turn and resets ResumeHandle
// so the next turn starts a fresh, low-token thread with key context preserved.
func (s *replSession) Compact() {
	if len(s.Turns) == 0 {
		return
	}
	var sb strings.Builder
	sb.WriteString("Compacted session checkpoint:\n")
	for i, t := range s.Turns {
		u := strings.TrimSpace(t.User)
		if len(u) > 180 {
			u = u[:180] + "..."
		}
		a := strings.TrimSpace(t.Assistant)
		if len(a) > 260 {
			a = a[:260] + "..."
		}
		fmt.Fprintf(&sb, "%d. User: %s\n   Outcome: %s\n", i+1, u, a)
	}
	s.Turns = []replTurn{{
		User:      "(session compacted)",
		Assistant: strings.TrimSpace(sb.String()),
	}}
	s.ResumeHandle = ""
	s.LastBackend = ""
}

// buildPromptWithHistory prepends a compact rolling transcript of recent turns so
// context survives even when switching backends or running stateless local models.
func (s *replSession) buildPromptWithHistory(userPrompt string) string {
	if len(s.Turns) == 0 {
		return userPrompt
	}
	start := 0
	if len(s.Turns) > 6 {
		start = len(s.Turns) - 6
	}
	var sb strings.Builder
	sb.WriteString("<conversation_history>\n")
	for _, t := range s.Turns[start:] {
		u := strings.TrimSpace(t.User)
		if len(u) > 600 {
			u = u[:600] + "..."
		}
		a := strings.TrimSpace(t.Assistant)
		if len(a) > 1200 {
			a = a[:1200] + "..."
		}
		sb.WriteString("User: ")
		sb.WriteString(u)
		sb.WriteString("\nAssistant: ")
		sb.WriteString(a)
		sb.WriteString("\n---\n")
	}
	sb.WriteString("</conversation_history>\n\nCurrent user request:\n")
	sb.WriteString(userPrompt)
	return sb.String()
}

func latestRunID(dbPath string) string {
	st, err := store.Open(dbPath)
	if err != nil {
		return ""
	}
	defer st.Close()
	runs, err := st.ListRuns(context.Background(), 1)
	if err != nil || len(runs) == 0 {
		return ""
	}
	return runs[0].RunID
}

func (s *replSession) recordLatestTurn(dbPath, prevRunID, userPrompt string) {
	st, err := store.Open(dbPath)
	if err != nil {
		return
	}
	defer st.Close()

	runs, err := st.ListRuns(context.Background(), 1)
	if err != nil || len(runs) == 0 {
		return
	}
	latest := runs[0]
	if latest.RunID == prevRunID || latest.Status != "completed" {
		return
	}
	ans := extractFinalAnswer(st, latest.RunID)
	s.Turns = append(s.Turns, replTurn{
		User:      userPrompt,
		Assistant: ans,
	})
	if latest.ResumeHandle != "" {
		s.LastBackend = latest.Backend
		s.ResumeHandle = latest.ResumeHandle
	}
}

func printResumableSessions(dbPath string, c bool) {
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
		return
	}
	defer st.Close()

	runs, err := st.ListRuns(context.Background(), 12)
	if err != nil || len(runs) == 0 {
		fmt.Println("  No previous sessions recorded in this workspace yet.")
		return
	}
	fmt.Printf("  %s\n", paint(c, ansiDim, "Recent sessions (use `/resume last` or `/resume <run_id|uuid>`):"))
	for _, r := range runs {
		promptOneLine := strings.ReplaceAll(strings.TrimSpace(r.Prompt), "\n", " ")
		if idx := strings.LastIndex(promptOneLine, "Task:"); idx >= 0 {
			promptOneLine = strings.TrimSpace(promptOneLine[idx+5:])
		}
		handleTag := paint(c, ansiDim, "(transcript only)")
		if r.ResumeHandle != "" {
			short := r.ResumeHandle
			if len(short) > 12 {
				short = short[:12] + "…"
			}
			handleTag = paint(c, ansiCyan, "resume:"+short)
		}
		fmt.Printf("    %s  %-8s  %s  %s\n",
			paint(c, ansiBold, r.RunID),
			paint(c, ansiDim, r.Backend),
			handleTag,
			truncateVisible(promptOneLine, 48))
	}
}

func (s *replSession) resumeFromStore(dbPath, target string) (string, error) {
	target = strings.TrimSpace(target)
	st, err := store.Open(dbPath)
	if err != nil {
		return "", err
	}
	defer st.Close()

	runs, err := st.ListRuns(context.Background(), 100)
	if err != nil {
		return "", err
	}

	var matched *store.RunSummary
	if strings.EqualFold(target, "last") || strings.EqualFold(target, "latest") {
		for i := range runs {
			if runs[i].ResumeHandle != "" {
				matched = &runs[i]
				break
			}
		}
		if matched == nil && len(runs) > 0 {
			matched = &runs[0]
		}
	} else {
		for i := range runs {
			r := &runs[i]
			if r.RunID == target || strings.HasPrefix(r.RunID, target) ||
				(r.ResumeHandle != "" && (r.ResumeHandle == target || strings.HasPrefix(r.ResumeHandle, target))) {
				matched = r
				break
			}
		}
	}

	if matched == nil {
		// Allow resuming an arbitrary Codex/Claude session UUID directly even if not in this repo's SQLite.
		if len(target) >= 8 && strings.Contains(target, "-") {
			s.Reset()
			s.LastBackend = "codex"
			s.ResumeHandle = target
			s.Turns = append(s.Turns, replTurn{User: "(resumed external session " + target + ")", Assistant: ""})
			return fmt.Sprintf("attached to session %s (codex) — next prompt will resume it", target), nil
		}
		return "", fmt.Errorf("session %q not found (run `/resume` to list sessions)", target)
	}

	s.Reset()
	ans := extractFinalAnswer(st, matched.RunID)
	s.Turns = append(s.Turns, replTurn{
		User:      matched.Prompt,
		Assistant: ans,
	})
	if matched.ResumeHandle != "" {
		s.LastBackend = matched.Backend
		s.ResumeHandle = matched.ResumeHandle
		return fmt.Sprintf("resumed %s (%s · %s) — next prompt continues this thread", matched.RunID, matched.Backend, matched.ResumeHandle), nil
	}
	return fmt.Sprintf("loaded transcript from %s (%s) — next prompt includes its context", matched.RunID, matched.Backend), nil
}
