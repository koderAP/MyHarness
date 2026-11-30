package native

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/policy"
	"github.com/myharness/harness/internal/sandbox"
)

const (
	maxViewLines      = 120
	maxSearchHits     = 50
	spillThresholdLen = 4000
	defaultRunTimeout = 30 * time.Second
)

// ToolSpec matches the OpenAI /v1/chat/completions function tool schema.
type ToolSpec struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ACITools returns the small, typed 5-tool set optimized for 1B-14B local models.
func ACITools() []ToolSpec {
	return []ToolSpec{
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "view",
				Description: "Read a file with line numbers (capped at 120 lines per call).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":       map[string]any{"type": "string", "description": "Relative file path inside workspace"},
						"start_line": map[string]any{"type": "integer", "description": "1-based starting line (default 1)"},
						"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive ending line (default start_line+99)"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "search",
				Description: "Regex search across workspace files, returning up to 50 file:line hits.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern": map[string]any{"type": "string", "description": "Regular expression pattern"},
						"glob":    map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. *.go)"},
					},
					"required": []string{"pattern"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "edit",
				Description: "Replace an exact, unique text snippet in a file (syntax-checked for .go and .json before saving).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":     map[string]any{"type": "string", "description": "Relative file path"},
						"old_text": map[string]any{"type": "string", "description": "Exact existing text to replace (empty to create new file)"},
						"new_text": map[string]any{"type": "string", "description": "Replacement text"},
					},
					"required": []string{"path", "new_text"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "run",
				Description: "Run a shell command inside the workspace sandbox (large outputs are spilled to .harness/blobs/).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command":     map[string]any{"type": "string", "description": "Shell command to execute"},
						"timeout_sec": map[string]any{"type": "integer", "description": "Timeout in seconds (default 30, max 120)"},
					},
					"required": []string{"command"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "submit",
				Description: "Finish the task and return a concise summary of changes and verification results.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"summary": map[string]any{"type": "string", "description": "Final response summarizing what was done"},
					},
					"required": []string{"summary"},
				},
			},
		},
	}
}

// ToolExecResult is the structured outcome of executing one ACI tool.
type ToolExecResult struct {
	Output    string
	Status    string // completed | failed
	ExitCode  *int
	Files     []string
	Submitted bool
	Summary   string
}

// ToolExecutor runs the 5 ACI tools safely inside workdir.
type ToolExecutor struct {
	Workdir     string
	Permissions adapter.PermissionProfile
	Policy      *policy.Engine
}

func (t *ToolExecutor) policyEngine() *policy.Engine {
	if t.Policy != nil {
		return t.Policy
	}
	return policy.NewEngine(filepath.Join(t.Workdir, ".harness", "policy.json"))
}

// Execute dispatches a single tool call by name and JSON arguments.
func (t *ToolExecutor) Execute(ctx context.Context, name string, rawArgs string) ToolExecResult {
	switch name {
	case "view":
		var a struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &a); err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: invalid view args: %v", err), Status: "failed"}
		}
		return t.execView(a.Path, a.StartLine, a.EndLine)

	case "search":
		var a struct {
			Pattern string `json:"pattern"`
			Glob    string `json:"glob"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &a); err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: invalid search args: %v", err), Status: "failed"}
		}
		return t.execSearch(a.Pattern, a.Glob)

	case "edit":
		var a struct {
			Path    string `json:"path"`
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &a); err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: invalid edit args: %v", err), Status: "failed"}
		}
		return t.execEdit(a.Path, a.OldText, a.NewText)

	case "run":
		var a struct {
			Command    string `json:"command"`
			TimeoutSec int    `json:"timeout_sec"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &a); err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: invalid run args: %v", err), Status: "failed"}
		}
		return t.execRun(ctx, a.Command, a.TimeoutSec)

	case "submit":
		var a struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal([]byte(rawArgs), &a)
		return ToolExecResult{
			Output:    "submitted",
			Status:    "completed",
			Submitted: true,
			Summary:   a.Summary,
		}

	default:
		return ToolExecResult{Output: fmt.Sprintf("error: unknown tool %q", name), Status: "failed"}
	}
}

func (t *ToolExecutor) safePath(rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("path is required")
	}
	absBase, err := filepath.Abs(t.Workdir)
	if err != nil {
		return "", err
	}
	target := rel
	if !filepath.IsAbs(target) {
		target = filepath.Join(absBase, target)
	}
	target = filepath.Clean(target)
	r, err := filepath.Rel(absBase, target)
	if err != nil || strings.HasPrefix(r, "..") {
		return "", fmt.Errorf("path %q escapes workspace", rel)
	}
	return target, nil
}

func (t *ToolExecutor) execView(rel string, start, end int) ToolExecResult {
	full, err := t.safePath(rel)
	if err != nil {
		return ToolExecResult{Output: "error: " + err.Error(), Status: "failed"}
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return ToolExecResult{Output: fmt.Sprintf("error: read %s: %v", rel, err), Status: "failed"}
	}
	lines := strings.Split(string(data), "\n")
	if start < 1 {
		start = 1
	}
	if end < start {
		end = start + 99
	}
	if end-start+1 > maxViewLines {
		end = start + maxViewLines - 1
	}
	if start > len(lines) {
		return ToolExecResult{Output: fmt.Sprintf("error: start_line %d exceeds file length (%d lines)", start, len(lines)), Status: "failed"}
	}
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (lines %d-%d of %d):\n", rel, start, end, len(lines))
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%4d | %s\n", i, lines[i-1])
	}
	if end >= len(lines) {
		b.WriteString("[EOF — end of file reached]\n")
	}
	return ToolExecResult{Output: b.String(), Status: "completed"}
}

func (t *ToolExecutor) execSearch(pattern, glob string) ToolExecResult {
	if pattern == "" {
		return ToolExecResult{Output: "error: pattern is required", Status: "failed"}
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		// Small local models frequently pass unescaped code snippets (e.g. `func (b *Foo)`).
		// Fall back to literal search rather than failing the turn.
		re = regexp.MustCompile(regexp.QuoteMeta(pattern))
	}

	hits, truncated := t.scanWithRegex(re, glob)
	// If a regex with metacharacters matched 0 lines, retry as a literal substring search.
	if len(hits) == 0 && regexp.QuoteMeta(pattern) != pattern {
		litRe := regexp.MustCompile(regexp.QuoteMeta(pattern))
		hits, truncated = t.scanWithRegex(litRe, glob)
	}

	if len(hits) == 0 {
		return ToolExecResult{Output: "no matches found", Status: "completed"}
	}
	out := strings.Join(hits, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (capped at %d hits; narrow pattern or glob)", maxSearchHits)
	}
	return ToolExecResult{Output: out, Status: "completed"}
}

func (t *ToolExecutor) scanWithRegex(re *regexp.Regexp, glob string) ([]string, bool) {
	var hits []string
	truncated := false
	_ = filepath.WalkDir(t.Workdir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".harness", "node_modules", "vendor", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(t.Workdir, path)
		if glob != "" && !matchesGlob(glob, rel, d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 1<<20 {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()

		sc := bufio.NewScanner(f)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			txt := sc.Text()
			if re.MatchString(txt) {
				if len(txt) > 140 {
					txt = txt[:137] + "..."
				}
				hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, lineNo, txt))
				if len(hits) >= maxSearchHits {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	return hits, truncated
}

func matchesGlob(glob, relPath, baseName string) bool {
	g := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(glob), "./"))
	r := filepath.ToSlash(relPath)
	if g == "" || g == r || g == baseName {
		return true
	}
	if ok, _ := filepath.Match(g, baseName); ok {
		return true
	}
	if ok, _ := filepath.Match(g, r); ok {
		return true
	}
	// Support directory prefixes (e.g. glob="internal/cost" or "internal/cost/").
	if strings.HasPrefix(r, strings.TrimSuffix(g, "/")+"/") {
		return true
	}
	return false
}

func (t *ToolExecutor) execEdit(rel, oldText, newText string) ToolExecResult {
	if t.Permissions == adapter.PermReadOnly {
		return ToolExecResult{Output: "error: edit denied in read-only permission mode", Status: "failed"}
	}
	if dec := t.policyEngine().CheckWrite(rel); !dec.Allowed {
		return ToolExecResult{Output: "error: " + dec.Reason, Status: "failed"}
	}
	full, err := t.safePath(rel)
	if err != nil {
		return ToolExecResult{Output: "error: " + err.Error(), Status: "failed"}
	}

	var updated string
	fuzzyApplied := false
	if oldText == "" {
		updated = newText
	} else {
		raw, err := os.ReadFile(full)
		if err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: read %s: %v", rel, err), Status: "failed"}
		}
		content := string(raw)
		count := strings.Count(content, oldText)
		if count == 1 {
			updated = strings.Replace(content, oldText, newText, 1)
		} else if count > 1 {
			return ToolExecResult{Output: fmt.Sprintf("error: old_text matched %d times in %s — include more surrounding context so it is unique", count, rel), Status: "failed"}
		} else {
			// Aider-style whitespace-tolerant unique fallback: recover when a small model
			// only drifted on trailing spaces or indentation while keeping uniqueness strict.
			if candidate, ok := fuzzyReplaceUnique(content, oldText, newText); ok {
				updated = candidate
				fuzzyApplied = true
			} else {
				return ToolExecResult{Output: fmt.Sprintf("error: old_text not found in %s — use view() to check exact lines", rel), Status: "failed"}
			}
		}
	}

	// Syntax guardrail in the tool layer (reject syntax-breaking edits before writing to disk).
	if synErr := checkSyntax(rel, updated); synErr != nil {
		return ToolExecResult{
			Output: fmt.Sprintf("error: edit rejected by syntax check (%s): %v", rel, synErr),
			Status: "failed",
		}
	}

	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return ToolExecResult{Output: fmt.Sprintf("error: mkdir: %v", err), Status: "failed"}
	}
	if err := os.WriteFile(full, []byte(updated), 0o644); err != nil {
		return ToolExecResult{Output: fmt.Sprintf("error: write %s: %v", rel, err), Status: "failed"}
	}

	msg := fmt.Sprintf("edited %s successfully", rel)
	if fuzzyApplied {
		msg += " (matched via whitespace-tolerant fallback)"
	}
	// OpenCode-style immediate compiler/type diagnostic feedback on .go edits (5s timeout).
	if strings.HasSuffix(strings.ToLower(rel), ".go") {
		if diag := quickGoPackageCheck(t.Workdir, rel); diag != "" {
			msg += "\n[compiler diagnostics]\n" + diag
		}
	}
	return ToolExecResult{
		Output: msg,
		Status: "completed",
		Files:  []string{rel},
	}
}

// fuzzyReplaceUnique matches oldText against content after trimming per-line leading/trailing
// whitespace, succeeding ONLY when there is a single unique match (Aider-style edit resilience).
func fuzzyReplaceUnique(content, oldText, newText string) (string, bool) {
	cLines := strings.Split(content, "\n")
	oLines := strings.Split(strings.TrimSuffix(oldText, "\n"), "\n")
	if len(oLines) == 0 || len(oLines) > len(cLines) {
		return "", false
	}
	matchIdx := -1
	matches := 0
	for i := 0; i <= len(cLines)-len(oLines); i++ {
		ok := true
		for j := 0; j < len(oLines); j++ {
			if strings.TrimSpace(cLines[i+j]) != strings.TrimSpace(oLines[j]) {
				ok = false
				break
			}
		}
		if ok {
			matches++
			matchIdx = i
			if matches > 1 {
				return "", false
			}
		}
	}
	if matches != 1 {
		return "", false
	}
	nLines := strings.Split(strings.TrimSuffix(newText, "\n"), "\n")
	out := make([]string, 0, len(cLines)-len(oLines)+len(nLines))
	out = append(out, cLines[:matchIdx]...)
	out = append(out, nLines...)
	out = append(out, cLines[matchIdx+len(oLines):]...)
	return strings.Join(out, "\n"), true
}

func quickGoPackageCheck(workdir, rel string) string {
	// Only run if workspace has a go.mod so isolated temp-dir unit tests stay instant.
	if _, err := os.Stat(filepath.Join(workdir, "go.mod")); err != nil {
		return ""
	}
	pkgDir := "./" + filepath.ToSlash(filepath.Dir(rel))
	if pkgDir == "./." {
		pkgDir = "."
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := sandbox.Command(ctx, sandbox.ModeReadOnly, workdir, "go vet "+pkgDir)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		txt := strings.TrimSpace(out.String())
		if len(txt) > 800 {
			txt = txt[:797] + "..."
		}
		return txt
	}
	return ""
}

func checkSyntax(rel, content string) error {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, rel, content, parser.AllErrors)
		return err
	case ".json":
		if !json.Valid([]byte(content)) {
			return fmt.Errorf("invalid JSON syntax")
		}
	}
	return nil
}

func (t *ToolExecutor) execRun(ctx context.Context, command string, timeoutSec int) ToolExecResult {
	if command == "" {
		return ToolExecResult{Output: "error: command is required", Status: "failed"}
	}
	if dec := t.policyEngine().CheckCommand(command); !dec.Allowed {
		return ToolExecResult{Output: "error: " + dec.Reason, Status: "failed"}
	}
	timeout := defaultRunTimeout
	if timeoutSec > 0 {
		if timeoutSec > 120 {
			timeoutSec = 120
		}
		timeout = time.Duration(timeoutSec) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	mode := sandbox.ModeWorkspaceOnly
	switch t.Permissions {
	case adapter.PermReadOnly:
		mode = sandbox.ModeReadOnly
	case adapter.PermFull:
		mode = sandbox.ModeFull
	}

	cmd := sandbox.Command(runCtx, mode, t.Workdir, command)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	exitCode := 0
	status := "completed"
	if err != nil {
		status = "failed"
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		} else {
			exitCode = 1
		}
	}

	rawOut := out.String()
	finalOut := t.maybeSpillOutput(rawOut)
	if exitCode != 0 {
		finalOut = fmt.Sprintf("exit_code=%d\n%s", exitCode, finalOut)
	}
	return ToolExecResult{
		Output:   finalOut,
		Status:   status,
		ExitCode: &exitCode,
	}
}

// maybeSpillOutput writes large tool outputs (>4 KB) to `.harness/blobs/` on disk
// and returns a compact head+tail preview + file path so prompts never bloat.
func (t *ToolExecutor) maybeSpillOutput(raw string) string {
	if len(raw) <= spillThresholdLen {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	name := hex.EncodeToString(sum[:8]) + ".log"
	blobDir := filepath.Join(t.Workdir, ".harness", "blobs")
	blobPath := filepath.Join(blobDir, name)
	if err := os.MkdirAll(blobDir, 0o755); err == nil {
		_ = os.WriteFile(blobPath, []byte(raw), 0o644)
	}

	head := raw[:1200]
	tail := raw[len(raw)-1200:]
	relPath := filepath.Join(".harness", "blobs", name)
	return fmt.Sprintf("%s\n\n... [%d chars spilled to %s — use view() to inspect] ...\n\n%s",
		head, len(raw)-2400, relPath, tail)
}
