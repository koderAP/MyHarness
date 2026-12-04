package main

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

// slashItem describes one interactive slash command for the live autocomplete dropdown.
type slashItem struct {
	Cmd       string
	Args      string
	Desc      string
	NeedsArgs bool
}

var slashCommands = []slashItem{
	{Cmd: "/mode", Args: "code|ask|plan|debug", Desc: "switch agent mode", NeedsArgs: true},
	{Cmd: "/backend", Args: "route|native|codex|claude|cursor", Desc: "switch backend", NeedsArgs: true},
	{Cmd: "/budget", Args: "<usd>", Desc: "set hard USD spend cap", NeedsArgs: true},
	{Cmd: "/new", Desc: "start a fresh conversation (clear context)"},
	{Cmd: "/compact", Desc: "compact multi-turn session into a crisp checkpoint"},
	{Cmd: "/resume", Args: "[last|run_id|uuid]", Desc: "list or resume a previous session in this repo", NeedsArgs: true},
	{Cmd: "/worktree", Args: "on|off", Desc: "toggle isolated git worktree per turn", NeedsArgs: true},
	{Cmd: "/status", Desc: "list recent runs & costs"},
	{Cmd: "/cost", Desc: "show per-model spend & prompt-cache savings"},
	{Cmd: "/credits", Args: "[set <provider> <$>]", Desc: "show remaining credits, auth status & billing links"},
	{Cmd: "/swarm", Args: "<goal>", Desc: "run parallel explore -> isolated coder + verify swarm", NeedsArgs: true},
	{Cmd: "/cache", Args: "[clear]", Desc: "show or clear SQLite persistent KV/OCR cache"},
	{Cmd: "/diff", Args: "<runA> <runB>", Desc: "compare two runs side-by-side", NeedsArgs: true},
	{Cmd: "/repomap", Desc: "print compact AST workspace symbol map"},
	{Cmd: "/verify", Desc: "run declarative harness.pipeline.yaml checks"},
	{Cmd: "/web", Desc: "launch read-only cost & trace web dashboard"},
	{Cmd: "/undo", Args: "<run_id>", Desc: "rollback run worktree to last checkpoint", NeedsArgs: true},
	{Cmd: "/clear", Desc: "clear screen and refresh Home Card"},
	{Cmd: "/help", Desc: "show command reference"},
	{Cmd: "/quit", Desc: "exit MyHarness"},
}

// filterSlashCommands returns commands matching prefix (e.g. "/", "/b", "/mo").
func filterSlashCommands(input string) []slashItem {
	if !strings.HasPrefix(input, "/") || strings.Contains(input, "\n") || strings.Contains(input, " ") {
		return nil
	}
	q := strings.ToLower(input)
	var out []slashItem
	for _, it := range slashCommands {
		if strings.HasPrefix(it.Cmd, q) {
			out = append(out, it)
		}
	}
	return out
}

// listWorkspaceFiles returns sorted relative file paths for live `@file` autocomplete.
func listWorkspaceFiles(ws string) []string {
	var files []string
	_ = filepath.WalkDir(ws, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".harness", "node_modules", "vendor", "bin", "models", "dist", "build", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(ws, path)
		if err == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		if len(files) >= 2000 {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	return files
}

// extractAtToken returns the active `@query` mention immediately before cursor (if any).
func extractAtToken(buf []rune, cursor int) (startIdx int, query string, ok bool) {
	if cursor > len(buf) {
		cursor = len(buf)
	}
	i := cursor - 1
	for i >= 0 {
		r := buf[i]
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return 0, "", false
		}
		if r == '@' {
			// Ignore email addresses (alphanumeric immediately before '@').
			if i > 0 {
				prev := buf[i-1]
				if prev != ' ' && prev != '\t' && prev != '\n' && prev != '(' && prev != '[' && prev != '"' && prev != '\'' {
					return 0, "", false
				}
			}
			return i, string(buf[i+1 : cursor]), true
		}
		i--
	}
	return 0, "", false
}

// filterFileMentions ranks workspace files matching query (basename prefix -> basename contains -> path contains).
func filterFileMentions(files []string, query string, max int) []string {
	if max <= 0 {
		max = 8
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		if len(files) > max {
			return files[:max]
		}
		return files
	}
	var tier1, tier2, tier3 []string
	for _, f := range files {
		lf := strings.ToLower(f)
		base := strings.ToLower(filepath.Base(f))
		switch {
		case strings.HasPrefix(base, q):
			tier1 = append(tier1, f)
		case strings.Contains(base, q):
			tier2 = append(tier2, f)
		case strings.Contains(lf, q):
			tier3 = append(tier3, f)
		}
	}
	all := append(append(tier1, tier2...), tier3...)
	if len(all) > max {
		return all[:max]
	}
	return all
}

func fileKindBadge(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		return "pdf "
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return "img "
	case ".md", ".txt", ".tex":
		return "doc "
	default:
		return "file"
	}
}

// readBoxedInput renders a rounded boxed input composer with:
//   - live `/` slash-command autocomplete dropdown (Up/Down/Tab/Enter)
//   - live `@file` fuzzy workspace file autocomplete dropdown (code, PDFs, images)
//   - true terminal bracketed paste (\x1b[?2004h) for arbitrary multi-line copy-paste
//   - cursor editing (Left/Right/Home/End/Backspace/Delete/Ctrl+U/Ctrl+J newline)
//   - command history navigation (Up/Down when dropdown is closed)
//
// Returns (text, ok). ok=false signals EOF or Ctrl+C exit.
func readBoxedInput(ws, badge string, history []string, color bool) (string, bool) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			return "", false
		}
		return sc.Text(), true
	}

	oldState, err := term.MakeRaw(fd)
	if err != nil {
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			return "", false
		}
		return sc.Text(), true
	}
	defer func() {
		// Disable bracketed paste and restore cooked terminal state cleanly.
		fmt.Print("\x1b[?2004l\x1b[?25h")
		_ = term.Restore(fd, oldState)
	}()

	// Enable bracketed paste mode so multi-line pastes never auto-submit on newlines.
	fmt.Print("\x1b[?2004h")

	var buf []rune
	cursor := 0
	menuIdx := 0
	histIdx := len(history)
	savedDraft := ""
	inPaste := false
	wsFiles := listWorkspaceFiles(ws)

	// Track rendered box geometry for clean in-place redraws.
	prevCursorRow := 0

	getBoxWidth := func() int {
		w, _, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil || w < 56 {
			return 76
		}
		if w > 100 {
			return 100
		}
		return w - 2
	}

	redraw := func(final bool) {
		bw := getBoxWidth()
		innerW := bw - 4 // "│ " + content + " │"
		if innerW < 20 {
			innerW = 20
		}

		var sb strings.Builder
		sb.WriteString("\x1b[?25l") // hide cursor while painting
		if prevCursorRow > 0 {
			fmt.Fprintf(&sb, "\x1b[%dA", prevCursorRow)
		}
		sb.WriteString("\r\x1b[J") // clear from top of box to bottom of screen

		bdr := func(s string) string { return paint(color, ansiCyan, s) }

		// Top border with live badge
		topTitle := " " + badge + " "
		fill := bw - 2 - 1 - visibleLen(topTitle)
		if fill < 1 {
			fill = 1
		}
		sb.WriteString(bdr("╭─") + paint(color, ansiDim, topTitle) + bdr(strings.Repeat("─", fill)+"╮") + "\r\n")

		// Format input lines inside box (support multi-line pastes cleanly!)
		text := string(buf)
		lines := strings.Split(text, "\n")
		maxVisible := 6
		truncatedLines := 0
		if len(lines) > maxVisible {
			truncatedLines = len(lines) - maxVisible
			lines = lines[len(lines)-maxVisible:]
		}

		// Compute cursor (row, col) on the visible content
		curLineIdx, curCol := cursorLineCol(buf, cursor)
		if truncatedLines > 0 {
			curLineIdx -= truncatedLines
			if curLineIdx < 0 {
				curLineIdx = 0
			}
		}

		promptPrefix := paint(color, ansiCyan+ansiBold, "❯ ")
		contPrefix := paint(color, ansiDim, "· ")
		textW := innerW - 2 // subtract "❯ " or "· "

		if truncatedLines > 0 {
			note := paint(color, ansiDim, fmt.Sprintf("  [+%d earlier pasted line(s)]", truncatedLines))
			sb.WriteString(bdr("│ ") + padANSI(note, innerW) + bdr(" │") + "\r\n")
		}

		for i, ln := range lines {
			pref := contPrefix
			if i == 0 && truncatedLines == 0 {
				pref = promptPrefix
			}
			disp := ln
			if len([]rune(disp)) > textW {
				// Keep the tail around the cursor visible on very long single lines
				rs := []rune(disp)
				disp = "…" + string(rs[len(rs)-textW+1:])
			}
			sb.WriteString(bdr("│ ") + pref + padANSI(disp, textW) + bdr(" │") + "\r\n")
		}

		// Bottom border with subtle shortcut hint
		hint := " / commands · @ files · Tab complete · Enter send · Ctrl+C exit "
		if len(lines) > 1 {
			hint = fmt.Sprintf(" %d lines · Enter send · Ctrl+U clear · Ctrl+C exit ", len(strings.Split(text, "\n")))
		}
		if visibleLen(hint) > bw-4 {
			hint = " / commands · @ files · Enter send · Ctrl+C exit "
		}
		bfill := bw - 2 - 1 - visibleLen(hint)
		if bfill < 1 {
			bfill = 1
		}
		sb.WriteString(bdr("╰─") + paint(color, ansiDim, hint) + bdr(strings.Repeat("─", bfill)+"╯"))

		// Live autocomplete dropdown: `/` slash commands OR `@file` mentions
		menuLines := 0
		if !final {
			if matches := filterSlashCommands(text); len(matches) > 0 {
				if menuIdx >= len(matches) {
					menuIdx = len(matches) - 1
				}
				if menuIdx < 0 {
					menuIdx = 0
				}
				for i, it := range matches {
					sb.WriteString("\r\n")
					menuLines++
					cmdLabel := it.Cmd
					if it.Args != "" {
						cmdLabel += " " + it.Args
					}
					if i == menuIdx {
						sb.WriteString("  " + paint(color, ansiBold+ansiCyan, "▸ "+padRight(cmdLabel, 34)) + " " + paint(color, ansiBold, it.Desc))
					} else {
						sb.WriteString("    " + paint(color, ansiDim, padRight(cmdLabel, 34)) + " " + paint(color, ansiDim, it.Desc))
					}
				}
			} else if _, q, ok := extractAtToken(buf, cursor); ok {
				fMatches := filterFileMentions(wsFiles, q, 8)
				if len(fMatches) > 0 {
					if menuIdx >= len(fMatches) {
						menuIdx = len(fMatches) - 1
					}
					if menuIdx < 0 {
						menuIdx = 0
					}
					for i, f := range fMatches {
						sb.WriteString("\r\n")
						menuLines++
						tag := fileKindBadge(f)
						if i == menuIdx {
							sb.WriteString("  " + paint(color, ansiBold+ansiCyan, "▸ @"+f) + "  " + paint(color, ansiGreen, "["+strings.TrimSpace(tag)+"]"))
						} else {
							sb.WriteString("    " + paint(color, ansiDim, "@"+f+"  ["+strings.TrimSpace(tag)+"]"))
						}
					}
				}
			}
		}

		totalRowsBelowTop := 1 + len(lines) + menuLines // 1 for bottom border
		if truncatedLines > 0 {
			totalRowsBelowTop++
		}

		if final {
			sb.WriteString("\r\n\x1b[?25h")
			fmt.Print(sb.String())
			return
		}

		// Move cursor back up from the last drawn line into the exact box cell
		targetRow := 1 + curLineIdx // row 0 is top border
		if truncatedLines > 0 {
			targetRow++
		}
		up := totalRowsBelowTop - targetRow
		if up > 0 {
			fmt.Fprintf(&sb, "\x1b[%dA", up)
		}
		col := 5 + curCol // "│ " (2) + "❯ " (2) + 1-based ANSI column
		if col > bw-2 {
			col = bw - 2
		}
		fmt.Fprintf(&sb, "\r\x1b[%dC\x1b[?25h", col-1)
		prevCursorRow = targetRow

		fmt.Print(sb.String())
	}

	redraw(false)

	reader := bufio.NewReader(os.Stdin)
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if err == io.EOF {
				redraw(true)
				return "", false
			}
			redraw(true)
			return "", false
		}

		// Handle ESC sequences (arrows, Delete, Alt+Enter, Bracketed Paste start/end)
		if b == 0x1b {
			if reader.Buffered() == 0 {
				// Bare ESC: close slash menu or clear buffer
				if strings.HasPrefix(string(buf), "/") {
					buf = nil
					cursor = 0
					menuIdx = 0
					redraw(false)
				}
				continue
			}
			next, err := reader.ReadByte()
			if err != nil {
				continue
			}
			// Alt+Enter -> insert newline
			if next == '\r' || next == '\n' {
				buf = insertRune(buf, cursor, '\n')
				cursor++
				redraw(false)
				continue
			}
			if next == '[' {
				seq := readCSISequence(reader)
				switch seq {
				case "200~":
					inPaste = true
					continue
				case "201~":
					inPaste = false
					redraw(false)
					continue
				}
				if inPaste {
					continue
				}
				matches := filterSlashCommands(string(buf))
				_, atQ, atOK := extractAtToken(buf, cursor)
				var fMatches []string
				if len(matches) == 0 && atOK {
					fMatches = filterFileMentions(wsFiles, atQ, 8)
				}
				menuLen := len(matches)
				if menuLen == 0 {
					menuLen = len(fMatches)
				}
				switch seq {
				case "A": // Up arrow
					if menuLen > 0 {
						menuIdx = (menuIdx - 1 + menuLen) % menuLen
					} else if len(history) > 0 && histIdx > 0 {
						if histIdx == len(history) {
							savedDraft = string(buf)
						}
						histIdx--
						buf = []rune(history[histIdx])
						cursor = len(buf)
					}
				case "B": // Down arrow
					if menuLen > 0 {
						menuIdx = (menuIdx + 1) % menuLen
					} else if histIdx < len(history) {
						histIdx++
						if histIdx == len(history) {
							buf = []rune(savedDraft)
						} else {
							buf = []rune(history[histIdx])
						}
						cursor = len(buf)
					}
				case "C": // Right arrow
					if cursor < len(buf) {
						cursor++
					}
				case "D": // Left arrow
					if cursor > 0 {
						cursor--
					}
				case "H": // Home
					cursor = 0
				case "F": // End
					cursor = len(buf)
				case "3~": // Delete
					if cursor < len(buf) {
						buf = append(buf[:cursor], buf[cursor+1:]...)
					}
				}
				redraw(false)
			}
			continue
		}

		// Inside bracketed paste: buffer EVERY character (including newlines & tabs) without submitting!
		if inPaste {
			if b == '\r' {
				// Normalize \r\n or bare \r to \n
				if reader.Buffered() > 0 {
					if peek, err := reader.Peek(1); err == nil && len(peek) == 1 && peek[0] == '\n' {
						_, _ = reader.ReadByte()
					}
				}
				buf = insertRune(buf, cursor, '\n')
				cursor++
				continue
			}
			if b == '\t' {
				buf = insertRune(buf, cursor, ' ')
				buf = insertRune(buf, cursor+1, ' ')
				cursor += 2
				continue
			}
			r := readUTF8Rune(b, reader)
			buf = insertRune(buf, cursor, r)
			cursor++
			continue
		}

		// Normal interactive keys
		switch b {
		case 3: // Ctrl+C
			redraw(true)
			return "", false
		case 4: // Ctrl+D
			if len(buf) == 0 {
				redraw(true)
				return "", false
			}
		case 1: // Ctrl+A (Home)
			cursor = 0
		case 5: // Ctrl+E (End)
			cursor = len(buf)
		case 21: // Ctrl+U (Clear line)
			buf = nil
			cursor = 0
			menuIdx = 0
		case 10: // Ctrl+J -> insert newline
			buf = insertRune(buf, cursor, '\n')
			cursor++
		case 9: // Tab -> autocomplete selected slash command OR @file mention
			if matches := filterSlashCommands(string(buf)); len(matches) > 0 {
				sel := matches[menuIdx%len(matches)]
				fill := sel.Cmd
				if sel.NeedsArgs {
					fill += " "
				}
				buf = []rune(fill)
				cursor = len(buf)
				menuIdx = 0
			} else if atStart, atQ, atOK := extractAtToken(buf, cursor); atOK {
				if fMatches := filterFileMentions(wsFiles, atQ, 8); len(fMatches) > 0 {
					sel := fMatches[menuIdx%len(fMatches)]
					rep := []rune("@" + sel + " ")
					buf = append(append([]rune{}, buf[:atStart]...), append(rep, buf[cursor:]...)...)
					cursor = atStart + len(rep)
					menuIdx = 0
				}
			}
		case 13: // Enter
			if matches := filterSlashCommands(string(buf)); len(matches) > 0 {
				sel := matches[menuIdx%len(matches)]
				if sel.NeedsArgs && string(buf) != sel.Cmd {
					// Autocomplete command + space so user can enter the argument
					buf = []rune(sel.Cmd + " ")
					cursor = len(buf)
					menuIdx = 0
					redraw(false)
					continue
				}
				buf = []rune(sel.Cmd)
				cursor = len(buf)
			} else if atStart, atQ, atOK := extractAtToken(buf, cursor); atOK {
				if fMatches := filterFileMentions(wsFiles, atQ, 8); len(fMatches) > 0 {
					sel := fMatches[menuIdx%len(fMatches)]
					// If user hasn't already completed the exact path, insert `@path ` and stay in composer!
					if atQ != sel {
						rep := []rune("@" + sel + " ")
						buf = append(append([]rune{}, buf[:atStart]...), append(rep, buf[cursor:]...)...)
						cursor = atStart + len(rep)
						menuIdx = 0
						redraw(false)
						continue
					}
				}
			}
			redraw(true)
			return string(buf), true
		case 127, 8: // Backspace
			if cursor > 0 {
				buf = append(buf[:cursor-1], buf[cursor:]...)
				cursor--
				menuIdx = 0
			}
		default:
			if b >= 32 {
				r := readUTF8Rune(b, reader)
				buf = insertRune(buf, cursor, r)
				cursor++
				menuIdx = 0
			}
		}
		redraw(false)
	}
}

func readCSISequence(r *bufio.Reader) string {
	var seq []byte
	for i := 0; i < 16; i++ {
		c, err := r.ReadByte()
		if err != nil {
			break
		}
		seq = append(seq, c)
		// CSI terminates on a byte in 0x40..0x7E
		if c >= 0x40 && c <= 0x7E {
			break
		}
	}
	return string(seq)
}

func readUTF8Rune(first byte, r *bufio.Reader) rune {
	if first < 0x80 {
		return rune(first)
	}
	raw := []byte{first}
	for !utf8.FullRune(raw) && len(raw) < 4 {
		c, err := r.ReadByte()
		if err != nil {
			break
		}
		raw = append(raw, c)
	}
	rn, _ := utf8.DecodeRune(raw)
	return rn
}

func insertRune(buf []rune, idx int, r rune) []rune {
	if idx < 0 {
		idx = 0
	}
	if idx > len(buf) {
		idx = len(buf)
	}
	buf = append(buf, 0)
	copy(buf[idx+1:], buf[idx:])
	buf[idx] = r
	return buf
}

func cursorLineCol(buf []rune, cursor int) (line, col int) {
	if cursor > len(buf) {
		cursor = len(buf)
	}
	for i := 0; i < cursor; i++ {
		if buf[i] == '\n' {
			line++
			col = 0
		} else {
			col++
		}
	}
	return line, col
}
