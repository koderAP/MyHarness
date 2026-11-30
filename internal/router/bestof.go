package router

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/store"
)

// CandidateSpec describes one backend/model candidate in a Best-of-N fan-out.
type CandidateSpec struct {
	Backend string `json:"backend"`
	Model   string `json:"model,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

// CandidateResult records one candidate's run outcome and verifier score.
type CandidateResult struct {
	Spec         CandidateSpec     `json:"spec"`
	Run          *store.RunSummary `json:"run,omitempty"`
	RunErr       string            `json:"run_err,omitempty"`
	VerifyPassed bool              `json:"verify_passed"`
	VerifyOutput string            `json:"verify_output,omitempty"`
}

// BestOfConfig configures parallel Best-of-N execution across mixed backends.
type BestOfConfig struct {
	Candidates  []CandidateSpec
	VerifyCmd   string // e.g. "go test ./..."
	Permissions adapter.PermissionProfile
	Budget      cost.Budget // per-candidate budget cap
	NoWorktree  bool
}

// BestOfResult contains all candidate outcomes plus the selected winner
// (cheapest passing candidate, or lowest-cost completed candidate if no verifier was given).
type BestOfResult struct {
	Winner       *CandidateResult  `json:"winner,omitempty"`
	Candidates   []CandidateResult `json:"candidates"`
	TotalCostUSD float64           `json:"total_cost_usd"`
}

// ParseCandidates parses a comma-separated spec list like "native:local/myharness-sys1,codex:gpt-5.3-codex"
// or "native,codex".
func ParseCandidates(raw string) ([]CandidateSpec, error) {
	var out []CandidateSpec
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		backend, model, hasModel := strings.Cut(part, ":")
		backend = strings.TrimSpace(backend)
		model = strings.TrimSpace(model)
		if backend == "" {
			continue
		}
		if !hasModel && backend == "native" {
			model = "local/myharness-sys1"
		}
		out = append(out, CandidateSpec{Backend: backend, Model: model})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no valid candidates in %q", raw)
	}
	return out, nil
}

// RunBestOf fans out N candidates in parallel isolated worktrees, scores each with VerifyCmd,
// and picks the cheapest passing winner (cost-adjusted pass@1).
func RunBestOf(ctx context.Context, eng *daemon.Engine, prompt string, cfg BestOfConfig) (*BestOfResult, error) {
	if len(cfg.Candidates) == 0 {
		return nil, fmt.Errorf("at least one candidate is required")
	}
	perm := cfg.Permissions
	if perm == "" {
		perm = adapter.PermEditWorkspace
	}

	results := make([]CandidateResult, len(cfg.Candidates))
	var wg sync.WaitGroup

	for i, cand := range cfg.Candidates {
		wg.Add(1)
		go func(idx int, c CandidateSpec) {
			defer wg.Done()
			var env map[string]string
			if c.BaseURL != "" {
				env = map[string]string{"HARNESS_LOCAL_BASE_URL": c.BaseURL}
			}
			run, err := eng.StartRun(ctx, daemon.StartRunRequest{
				Backend:     c.Backend,
				Model:       c.Model,
				Prompt:      prompt,
				Permissions: perm,
				Budget:      cfg.Budget,
				NoWorktree:  cfg.NoWorktree,
				Env:         env,
			}, true)

			cr := CandidateResult{Spec: c, Run: run}
			if err != nil {
				cr.RunErr = err.Error()
				results[idx] = cr
				return
			}
			if run != nil && run.Status == "completed" {
				if cfg.VerifyCmd == "" {
					cr.VerifyPassed = true
				} else {
					out, verr := runVerify(ctx, run.Workdir, cfg.VerifyCmd)
					cr.VerifyOutput = trimStr(out, 300)
					cr.VerifyPassed = (verr == nil)
				}
			}
			results[idx] = cr
		}(i, cand)
	}
	wg.Wait()

	var totalCost float64
	for _, r := range results {
		if r.Run != nil {
			totalCost += r.Run.CostUSD
		}
	}

	// Pick the cheapest candidate that passed verification (tie-break: fewer output tokens).
	var passing []*CandidateResult
	for i := range results {
		if results[i].VerifyPassed && results[i].Run != nil {
			passing = append(passing, &results[i])
		}
	}
	sort.Slice(passing, func(i, j int) bool {
		ci, cj := passing[i].Run.CostUSD, passing[j].Run.CostUSD
		if ci != cj {
			return ci < cj
		}
		return passing[i].Run.OutputTokens < passing[j].Run.OutputTokens
	})

	out := &BestOfResult{
		Candidates:   results,
		TotalCostUSD: totalCost,
	}
	if len(passing) > 0 {
		w := *passing[0]
		out.Winner = &w
	}
	return out, nil
}
