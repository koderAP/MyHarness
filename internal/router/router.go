package router

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/store"
)

// TaskClass categorizes an incoming prompt for cost-aware tier selection.
type TaskClass string

const (
	ClassQuestion  TaskClass = "question"
	ClassSmallEdit TaskClass = "small-edit"
	ClassDebug     TaskClass = "debug"
	ClassMultiFile TaskClass = "multi-file"
)

// Config controls the System-1 (local $0) -> System-2 (frontier) escalation chain.
type Config struct {
	LocalBackend    string // default "native"
	LocalModel      string // default "ollama/qwen3:4b"
	LocalBaseURL    string // optional HARNESS_LOCAL_BASE_URL override
	EscalateBackend string // default "codex"
	EscalateModel   string // optional model override for System 2
	VerifyCmd       string // optional shell command run in worktree to verify System 1 (e.g. "go test ./...")
	Permissions     adapter.PermissionProfile
	Budget          cost.Budget
	NoWorktree      bool
	AlwaysTryLocal  bool // if true, even multi-file tasks try System 1 first
}

// RouteResult records the full outcome across System 1 and (if triggered) System 2.
type RouteResult struct {
	Class        TaskClass         `json:"class"`
	Escalated    bool              `json:"escalated"`
	EscalateWhy  string            `json:"escalate_why,omitempty"`
	LocalRun     *store.RunSummary `json:"local_run,omitempty"`
	FinalRun     *store.RunSummary `json:"final_run"`
	TotalCostUSD float64           `json:"total_cost_usd"`
}

// Classify uses fast zero-token heuristics to bucket a prompt before spending any API call.
func Classify(prompt string) TaskClass {
	p := strings.ToLower(strings.TrimSpace(prompt))

	for _, kw := range []string{"refactor", "migrate", "redesign", "across all", "multi-file", "entire repo", "architecture"} {
		if strings.Contains(p, kw) {
			return ClassMultiFile
		}
	}
	for _, kw := range []string{"explain", "summarize", "what does", "how does", "where is", "list all", "describe"} {
		if strings.HasPrefix(p, kw) || strings.Contains(p, " "+kw+" ") {
			return ClassQuestion
		}
	}
	for _, kw := range []string{"bug", "fix", "panic", "error", "failing", "crash", "race", "broken", "debug"} {
		if strings.Contains(p, kw) {
			return ClassDebug
		}
	}
	if len(p) > 360 {
		return ClassMultiFile
	}
	return ClassSmallEdit
}

// Run executes the System-1 -> System-2 cost-optimised routing flow.
func Run(ctx context.Context, eng *daemon.Engine, prompt string, cfg Config) (*RouteResult, error) {
	if cfg.LocalBackend == "" {
		cfg.LocalBackend = "native"
	}
	if cfg.LocalModel == "" {
		cfg.LocalModel = "ollama/qwen3:4b"
	}
	if cfg.EscalateBackend == "" {
		cfg.EscalateBackend = "codex"
	}
	if cfg.Permissions == "" {
		cfg.Permissions = adapter.PermEditWorkspace
	}

	class := Classify(prompt)
	res := &RouteResult{Class: class}

	// Skip System 1 only for explicitly heavy multi-file tasks unless AlwaysTryLocal is set.
	tryLocal := cfg.AlwaysTryLocal || class != ClassMultiFile

	if tryLocal {
		var env map[string]string
		if cfg.LocalBaseURL != "" {
			env = map[string]string{"HARNESS_LOCAL_BASE_URL": cfg.LocalBaseURL}
		}
		localRun, err := eng.StartRun(ctx, daemon.StartRunRequest{
			Backend:     cfg.LocalBackend,
			Model:       cfg.LocalModel,
			Prompt:      prompt,
			Permissions: cfg.Permissions,
			Budget:      cfg.Budget,
			NoWorktree:  cfg.NoWorktree,
			Env:         env,
		}, true)
		if err == nil && localRun != nil {
			res.LocalRun = localRun
			res.TotalCostUSD += localRun.CostUSD

			if localRun.Status == "completed" {
				if cfg.VerifyCmd == "" {
					res.FinalRun = localRun
					return res, nil
				}
				verifyOut, verifyErr := runVerify(ctx, localRun.Workdir, cfg.VerifyCmd)
				if verifyErr == nil {
					res.FinalRun = localRun
					return res, nil
				}
				res.Escalated = true
				res.EscalateWhy = fmt.Sprintf("local verification failed (%s): %s", cfg.VerifyCmd, trimStr(verifyOut, 400))
			} else {
				res.Escalated = true
				res.EscalateWhy = fmt.Sprintf("local run ended with status=%s (%s)", localRun.Status, trimStr(localRun.ErrorMsg, 240))
			}
		} else {
			res.Escalated = true
			if err != nil {
				res.EscalateWhy = fmt.Sprintf("local backend unavailable: %v", err)
			} else {
				res.EscalateWhy = "local run returned nil summary"
			}
		}
	} else {
		res.Escalated = true
		res.EscalateWhy = fmt.Sprintf("classified as %s; routed directly to System 2", class)
	}

	// Build a compact structured handoff (never raw transcripts!) for System 2.
	handoffPrompt := buildHandoffPrompt(ctx, eng.Store, prompt, res.LocalRun, res.EscalateWhy)
	parentID := ""
	if res.LocalRun != nil {
		parentID = res.LocalRun.RunID
	}

	remainingBudget := cfg.Budget
	if remainingBudget.MaxUSD > 0 && res.TotalCostUSD > 0 {
		rem := remainingBudget.MaxUSD - res.TotalCostUSD
		if rem < 0.01 {
			rem = 0.01
		}
		remainingBudget.MaxUSD = rem
	}

	finalRun, err := eng.StartRun(ctx, daemon.StartRunRequest{
		ParentRunID: parentID,
		Backend:     cfg.EscalateBackend,
		Model:       cfg.EscalateModel,
		Prompt:      handoffPrompt,
		Permissions: cfg.Permissions,
		Budget:      remainingBudget,
		NoWorktree:  cfg.NoWorktree,
	}, true)
	if err != nil {
		return res, err
	}
	res.FinalRun = finalRun
	res.TotalCostUSD += finalRun.CostUSD
	return res, nil
}

func buildHandoffPrompt(ctx context.Context, st *store.Store, originalPrompt string, localRun *store.RunSummary, reason string) string {
	if localRun == nil {
		return originalPrompt
	}
	files, _ := st.ListFilesTouched(ctx, localRun.RunID)
	var b strings.Builder
	b.WriteString(originalPrompt)
	b.WriteString("\n\n---\n[MyHarness System-1 -> System-2 Handoff]\n")
	fmt.Fprintf(&b, "Prior local attempt (%s / %s) escalated because: %s\n", localRun.Model, localRun.RunID, reason)
	if len(files) > 0 {
		fmt.Fprintf(&b, "Files touched during local attempt: %s\n", strings.Join(files, ", "))
	}
	b.WriteString("Start from a clean worktree and complete the task cleanly.")
	return b.String()
}

func runVerify(ctx context.Context, workdir, verifyCmd string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(vctx, "/bin/sh", "-c", verifyCmd)
	cmd.Dir = workdir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

func trimStr(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen && maxLen > 3 {
		return s[:maxLen-3] + "..."
	}
	return s
}
