package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/pipeline"
	"github.com/myharness/harness/internal/store"
)

// WorkerSpec defines one agent in a swarm.
type WorkerSpec struct {
	Name        string
	Role        string // explorer | coder | verifier
	Backend     string
	Model       string
	Prompt      string
	Permissions adapter.PermissionProfile
	NoWorktree  bool
}

// WorkerResult records the outcome of one swarm worker.
type WorkerResult struct {
	Name         string            `json:"name"`
	Role         string            `json:"role"`
	Run          *store.RunSummary `json:"run,omitempty"`
	Summary      string            `json:"summary,omitempty"`
	VerifyPassed bool              `json:"verify_passed,omitempty"`
	VerifyDetail string            `json:"verify_detail,omitempty"`
	Error        string            `json:"error,omitempty"`
	DurationMs   int64             `json:"duration_ms"`
}

// BlackboardMessage is a structured note posted by a worker for downstream workers.
type BlackboardMessage struct {
	Worker    string    `json:"worker"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

// Blackboard is a thread-safe shared message board for coordinating swarm phases.
type Blackboard struct {
	mu   sync.Mutex
	msgs []BlackboardMessage
}

func (b *Blackboard) Post(worker, role, content string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.msgs = append(b.msgs, BlackboardMessage{
		Worker:    worker,
		Role:      role,
		Content:   strings.TrimSpace(content),
		Timestamp: time.Now(),
	})
}

func (b *Blackboard) FormatContext(maxChars int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.msgs) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<swarm_blackboard>\n")
	for _, m := range b.msgs {
		txt := m.Content
		if len(txt) > 1500 {
			txt = txt[:1500] + "\n... [truncated]"
		}
		fmt.Fprintf(&sb, "[%s (%s)]\n%s\n---\n", m.Worker, m.Role, txt)
	}
	sb.WriteString("</swarm_blackboard>")
	out := sb.String()
	if maxChars > 0 && len(out) > maxChars {
		return out[:maxChars] + "\n... [blackboard truncated]"
	}
	return out
}

// Config controls a Swarm execution.
type Config struct {
	Goal            string
	Tasks           []string // optional explicit parallel shard tasks; if empty, runs 2 parallel explorers -> 1 isolated coder
	ExplorerBackend string   // default "codex" (or "native")
	ExplorerModel   string
	CoderBackend    string // default "codex"
	CoderModel      string
	MaxTotalUSD     float64 // hard USD cap shared across all workers
	Timeout         time.Duration
	NoWorktree      bool // if true, disables worktree isolation (not recommended for parallel writers)
	RunPipeline     bool // if true, auto-runs harness.pipeline.yaml on each coder worktree
}

// Result summarizes the full swarm run.
type Result struct {
	Goal         string              `json:"goal"`
	Explorers    []WorkerResult      `json:"explorers,omitempty"`
	Workers      []WorkerResult      `json:"workers"`
	Blackboard   []BlackboardMessage `json:"blackboard"`
	TotalCostUSD float64             `json:"total_cost_usd"`
	DurationMs   int64               `json:"duration_ms"`
}

// Run executes a disciplined, Cognition-safe Swarm:
//   - If cfg.Tasks is empty: Phase 1 fans out 2 read-only explorers in parallel (architecture + tests/risks)
//     onto the shared Blackboard, then Phase 2 launches an isolated-worktree coder with their synthesized context
//     and runs declarative pipeline verification.
//   - If cfg.Tasks is non-empty: launches one isolated-worktree worker per shard in parallel under the shared budget.
func Run(ctx context.Context, eng *daemon.Engine, cfg Config) (*Result, error) {
	if strings.TrimSpace(cfg.Goal) == "" && len(cfg.Tasks) == 0 {
		return nil, fmt.Errorf("swarm goal or tasks are required")
	}
	if cfg.ExplorerBackend == "" {
		cfg.ExplorerBackend = "codex"
	}
	if cfg.CoderBackend == "" {
		cfg.CoderBackend = "codex"
	}
	if cfg.MaxTotalUSD <= 0 {
		cfg.MaxTotalUSD = 1.00
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}

	t0 := time.Now()
	bb := &Blackboard{}
	res := &Result{Goal: cfg.Goal}

	if len(cfg.Tasks) > 0 {
		// Explicit parallel sharded writer fan-out (each in its own isolated git worktree).
		perWorkerUSD := cfg.MaxTotalUSD / float64(len(cfg.Tasks))
		specs := make([]WorkerSpec, len(cfg.Tasks))
		for i, task := range cfg.Tasks {
			specs[i] = WorkerSpec{
				Name:        fmt.Sprintf("worker-%d", i+1),
				Role:        "coder",
				Backend:     cfg.CoderBackend,
				Model:       cfg.CoderModel,
				Prompt:      task,
				Permissions: adapter.PermEditWorkspace,
				NoWorktree:  cfg.NoWorktree,
			}
		}
		res.Workers = runParallel(ctx, eng, specs, perWorkerUSD, cfg.Timeout, bb, cfg.RunPipeline)
		for _, w := range res.Workers {
			if w.Run != nil {
				res.TotalCostUSD += w.Run.CostUSD
			}
		}
		res.Blackboard = bb.msgs
		res.DurationMs = time.Since(t0).Milliseconds()
		return res, nil
	}

	// Default 2-phase Cognition-safe Swarm:
	// Phase 1: 2 parallel read-only explorers (zero write conflicts!)
	exploreUSD := cfg.MaxTotalUSD * 0.20
	explorerSpecs := []WorkerSpec{
		{
			Name:        "explorer-arch",
			Role:        "explorer",
			Backend:     cfg.ExplorerBackend,
			Model:       cfg.ExplorerModel,
			Permissions: adapter.PermReadOnly,
			NoWorktree:  true,
			Prompt: fmt.Sprintf(
				"Read-only exploration for goal: %s\n\nIdentify the exact files, key functions, and interfaces involved. Be concise (<=250 words) with exact file paths.",
				cfg.Goal,
			),
		},
		{
			Name:        "explorer-tests",
			Role:        "explorer",
			Backend:     cfg.ExplorerBackend,
			Model:       cfg.ExplorerModel,
			Permissions: adapter.PermReadOnly,
			NoWorktree:  true,
			Prompt: fmt.Sprintf(
				"Read-only test & edge-case exploration for goal: %s\n\nIdentify existing tests, invariants, edge cases, and verification commands. Be concise (<=250 words).",
				cfg.Goal,
			),
		},
	}
	res.Explorers = runParallel(ctx, eng, explorerSpecs, exploreUSD, cfg.Timeout, bb, false)
	for _, e := range res.Explorers {
		if e.Run != nil {
			res.TotalCostUSD += e.Run.CostUSD
		}
	}

	// Phase 2: Isolated writer worker armed with the explorers' blackboard findings.
	remUSD := cfg.MaxTotalUSD - res.TotalCostUSD
	if remUSD < 0.05 {
		remUSD = 0.05
	}
	coderPrompt := fmt.Sprintf(
		"%s\n\nGoal:\n%s\n\nUse the explorer findings above to implement the solution cleanly and verify tests.",
		bb.FormatContext(4000),
		cfg.Goal,
	)
	coderSpecs := []WorkerSpec{
		{
			Name:        "coder-1",
			Role:        "coder",
			Backend:     cfg.CoderBackend,
			Model:       cfg.CoderModel,
			Permissions: adapter.PermEditWorkspace,
			NoWorktree:  cfg.NoWorktree,
			Prompt:      coderPrompt,
		},
	}
	res.Workers = runParallel(ctx, eng, coderSpecs, remUSD, cfg.Timeout, bb, cfg.RunPipeline)
	for _, w := range res.Workers {
		if w.Run != nil {
			res.TotalCostUSD += w.Run.CostUSD
		}
	}
	res.Blackboard = bb.msgs
	res.DurationMs = time.Since(t0).Milliseconds()
	return res, nil
}

func runParallel(ctx context.Context, eng *daemon.Engine, specs []WorkerSpec, budgetUSD float64, timeout time.Duration, bb *Blackboard, runPipeline bool) []WorkerResult {
	results := make([]WorkerResult, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, spec WorkerSpec) {
			defer wg.Done()
			t0 := time.Now()
			wr := WorkerResult{Name: spec.Name, Role: spec.Role}

			effort := "medium"
			if spec.Role == "explorer" {
				effort = "low"
			}
			run, err := eng.StartRun(ctx, daemon.StartRunRequest{
				Backend:         spec.Backend,
				Model:           spec.Model,
				Prompt:          spec.Prompt,
				Permissions:     spec.Permissions,
				NoWorktree:      spec.NoWorktree,
				ReasoningEffort: effort,
				Budget: cost.Budget{
					MaxUSD: budgetUSD,
					WallMs: timeout.Milliseconds(),
				},
			}, true)
			wr.DurationMs = time.Since(t0).Milliseconds()
			if err != nil {
				wr.Error = err.Error()
				results[idx] = wr
				return
			}
			wr.Run = run
			wr.Summary = extractLastMsg(ctx, eng.Store, run.RunID)
			if wr.Summary != "" {
				bb.Post(spec.Name, spec.Role, wr.Summary)
			}

			if runPipeline && spec.Role == "coder" && run.Status == "completed" {
				if pl, _, perr := pipeline.Discover(run.Workdir); perr == nil && pl != nil {
					if pres, rerr := pipeline.Run(ctx, run.Workdir, pl); rerr == nil && pres != nil {
						wr.VerifyPassed = pres.Passed
						if !pres.Passed {
							wr.VerifyDetail = pres.FailureSummary()
						}
					}
				}
			}
			results[idx] = wr
		}(i, sp)
	}
	wg.Wait()
	return results
}

func extractLastMsg(ctx context.Context, st *store.Store, runID string) string {
	if st == nil || runID == "" {
		return ""
	}
	evs, err := st.ListEvents(ctx, runID, 0)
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
