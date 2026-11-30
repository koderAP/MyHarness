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
	var history []string

	for {
		fmt.Println()
		badge := fmt.Sprintf("%s · %s · cap $%.2f", backend, mode, maxUSD)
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
			case "/status":
				if err := cmdStatus(dbPath, sockPath, rest); err != nil {
					fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), err)
				}
			case "/cost":
				if err := cmdCost(dbPath, sockPath, rest); err != nil {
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

		// Execute natural-language task prompt directly!
		var runErr error
		if backend == "route" {
			routeArgs := []string{
				"--sys1-router", "--acon", "--repomap",
				"--max-usd", fmt.Sprintf("%.2f", maxUSD),
			}
			if mode == "ask" || mode == "plan" {
				routeArgs = append(routeArgs, "--sandbox", "read-only")
			}
			routeArgs = append(routeArgs, "--prompt", line)
			runErr = cmdRoute(ws, dbPath, routeArgs)
		} else {
			runArgs := []string{
				"--backend", backend,
				"--mode", mode,
				"--repomap",
				"--max-usd", fmt.Sprintf("%.2f", maxUSD),
				"--prompt", line,
			}
			if backend == "native" {
				runArgs = append(runArgs, "--model", sys1.PresetModel)
			}
			runErr = cmdRun(ws, dbPath, sockPath, runArgs)
		}
		if runErr != nil {
			fmt.Printf("  %s %v\n", paint(c, ansiRed, "✗"), runErr)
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
	fmt.Printf("    %s  %s\n", paint(c, ansiCyan, "/status  /cost  /diff <a> <b>  /repomap  /web  /undo <id>  /quit"), "")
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
