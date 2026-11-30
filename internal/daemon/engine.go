package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/worktree"
)

// Engine is the core control plane owned by harnessd (and usable embedded by the CLI).
type Engine struct {
	Workspace string
	Store     *store.Store
	Worktrees *worktree.Manager
	Adapters  *adapter.Registry
	Prices    *cost.PriceTable

	mu     sync.Mutex
	active map[string]*activeRun
}

type activeRun struct {
	handle       adapter.RunHandle
	cancel       context.CancelFunc
	budgetReason string
	mu           sync.Mutex
}

func (ar *activeRun) setHandle(h adapter.RunHandle) {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.handle = h
}

func (ar *activeRun) killHandle() error {
	ar.mu.Lock()
	h := ar.handle
	ar.mu.Unlock()
	if h == nil {
		return nil
	}
	return h.Kill()
}

func (ar *activeRun) setBudgetExceeded(reason string) {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.budgetReason == "" {
		ar.budgetReason = reason
	}
}

func (ar *activeRun) getBudgetReason() string {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.budgetReason
}

// StartRunRequest specifies a new agent run.
type StartRunRequest struct {
	TaskID           string                    `json:"task_id,omitempty"`
	ParentRunID      string                    `json:"parent_run_id,omitempty"`
	Backend          string                    `json:"backend"`
	Model            string                    `json:"model,omitempty"`
	Prompt           string                    `json:"prompt"`
	SystemAppend     string                    `json:"system_append,omitempty"`
	Permissions      adapter.PermissionProfile `json:"permissions,omitempty"`
	Budget           cost.Budget               `json:"budget"`
	NoWorktree       bool                      `json:"no_worktree,omitempty"`
	ResumeHandle     string                    `json:"resume_handle,omitempty"`
	ReasoningEffort  string                    `json:"reasoning_effort,omitempty"`
	OutputSchemaPath string                    `json:"output_schema_path,omitempty"`
	Images           []string                  `json:"images,omitempty"`
	Env              map[string]string         `json:"env,omitempty"`
}

// ResumeRunRequest resumes an interrupted or completed run.
type ResumeRunRequest struct {
	RunID  string      `json:"run_id"`
	Prompt string      `json:"prompt,omitempty"`
	Model  string      `json:"model,omitempty"`
	Budget cost.Budget `json:"budget"`
}

// NewEngine wires together the event store, worktree manager, pricing table, and adapter registry.
func NewEngine(workspace string, st *store.Store, reg *adapter.Registry, prices *cost.PriceTable) *Engine {
	if prices == nil {
		prices = cost.DefaultPriceTable()
	}
	return &Engine{
		Workspace: workspace,
		Store:     st,
		Worktrees: worktree.NewManager(workspace),
		Adapters:  reg,
		Prices:    prices,
		active:    make(map[string]*activeRun),
	}
}

// RecoverOnStart marks any runs left in 'running' state from a previous crash as 'interrupted'.
func (e *Engine) RecoverOnStart(ctx context.Context) ([]string, error) {
	return e.Store.MarkOrphanedRunsInterrupted(ctx)
}

// StartRun launches a new run asynchronously and returns its initial RunSummary.
// Pass wait=true to block until the run completes.
func (e *Engine) StartRun(ctx context.Context, req StartRunRequest, wait bool) (*store.RunSummary, error) {
	if req.Backend == "" {
		req.Backend = "codex"
	}
	if req.Prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	ad, err := e.Adapters.Get(req.Backend)
	if err != nil {
		return nil, err
	}

	taskID := req.TaskID
	if taskID == "" {
		taskID = "task-" + uuid.NewString()[:8]
	}
	runID := "run-" + uuid.NewString()[:8]

	workdir := e.Workspace
	branch := ""
	useWorktree := !req.NoWorktree && e.Worktrees.IsGitRepoWithHead(ctx)
	if useWorktree {
		wt, err := e.Worktrees.Create(ctx, taskID, runID)
		if err != nil {
			return nil, fmt.Errorf("create worktree: %w", err)
		}
		workdir = wt.Path
		branch = wt.Branch
	}

	perm := req.Permissions
	if perm == "" {
		perm = adapter.PermEditWorkspace
	}

	startEv, err := events.NewEvent(runID, events.KindRunStarted, "", "", events.RunStartedPayload{
		TaskID:      taskID,
		ParentRunID: req.ParentRunID,
		Backend:     req.Backend,
		Model:       req.Model,
		Workdir:     workdir,
		Branch:      branch,
		Prompt:      req.Prompt,
		MaxUSD:      req.Budget.MaxUSD,
		MaxTokens:   req.Budget.MaxTokens,
		WallMs:      req.Budget.WallMs,
	})
	if err != nil {
		return nil, err
	}
	if _, err := e.Store.AppendEvent(ctx, startEv, nil); err != nil {
		return nil, err
	}

	spec := adapter.RunSpec{
		TaskID:           taskID,
		RunID:            runID,
		ParentRunID:      req.ParentRunID,
		Workdir:          workdir,
		Prompt:           req.Prompt,
		SystemAppend:     req.SystemAppend,
		Model:            req.Model,
		Budget:           req.Budget,
		Permissions:      perm,
		ResumeHandle:     req.ResumeHandle,
		ReasoningEffort:  req.ReasoningEffort,
		OutputSchemaPath: req.OutputSchemaPath,
		Images:           req.Images,
		Env:              req.Env,
	}

	doneCh, err := e.launch(ad, spec, useWorktree)
	if err != nil {
		return nil, err
	}

	if wait {
		<-doneCh
	}
	return e.Store.GetRun(context.Background(), runID)
}

// ResumeRun continues an interrupted or prior run using its saved backend session handle and worktree.
func (e *Engine) ResumeRun(ctx context.Context, req ResumeRunRequest, wait bool) (*store.RunSummary, error) {
	prev, err := e.Store.GetRun(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	if prev == nil {
		return nil, fmt.Errorf("run %q not found", req.RunID)
	}
	ad, err := e.Adapters.Get(prev.Backend)
	if err != nil {
		return nil, err
	}

	resumeHandle := prev.ResumeHandle
	if resumeHandle == "" {
		if cp, _ := e.Store.LatestCheckpoint(ctx, req.RunID); cp != nil && cp.BackendSession != "" {
			resumeHandle = cp.BackendSession
		}
	}
	if resumeHandle == "" {
		return nil, fmt.Errorf("run %q has no saved backend resume handle", req.RunID)
	}

	workdir := prev.Workdir
	if _, err := os.Stat(workdir); err != nil {
		workdir = e.Workspace
	}

	model := req.Model
	if model == "" {
		model = prev.Model
	}
	budget := req.Budget
	if budget.MaxUSD == 0 {
		budget.MaxUSD = prev.MaxUSD
	}
	if budget.MaxTokens == 0 {
		budget.MaxTokens = prev.MaxTokens
	}
	prompt := req.Prompt
	if prompt == "" {
		prompt = "Continue from where you left off."
	}

	startEv, err := events.NewEvent(prev.RunID, events.KindRunStarted, "", resumeHandle, events.RunStartedPayload{
		TaskID:      prev.TaskID,
		ParentRunID: prev.ParentRunID,
		Backend:     prev.Backend,
		Model:       model,
		Workdir:     workdir,
		Branch:      prev.Branch,
		Prompt:      prompt,
		MaxUSD:      budget.MaxUSD,
		MaxTokens:   budget.MaxTokens,
		WallMs:      budget.WallMs,
		ResumedFrom: resumeHandle,
	})
	if err != nil {
		return nil, err
	}
	if _, err := e.Store.AppendEvent(ctx, startEv, nil); err != nil {
		return nil, err
	}

	spec := adapter.RunSpec{
		TaskID:       prev.TaskID,
		RunID:        prev.RunID,
		ParentRunID:  prev.ParentRunID,
		Workdir:      workdir,
		Prompt:       prompt,
		Model:        model,
		Budget:       budget,
		Permissions:  adapter.PermEditWorkspace,
		ResumeHandle: resumeHandle,
	}

	useWorktree := prev.Branch != "" && e.Worktrees.IsGitRepoWithHead(ctx)
	doneCh, err := e.launch(ad, spec, useWorktree)
	if err != nil {
		return nil, err
	}
	if wait {
		<-doneCh
	}
	return e.Store.GetRun(context.Background(), prev.RunID)
}

// CancelRun kills an active run's process group.
func (e *Engine) CancelRun(runID string) error {
	e.mu.Lock()
	ar, ok := e.active[runID]
	e.mu.Unlock()
	if !ok {
		return fmt.Errorf("run %q is not currently active", runID)
	}
	ar.cancel()
	return ar.killHandle()
}

func (e *Engine) launch(ad adapter.AgentAdapter, spec adapter.RunSpec, useWorktree bool) (<-chan struct{}, error) {
	runCtx, cancel := context.WithCancel(context.Background())
	if spec.Budget.WallMs > 0 {
		runCtx, cancel = context.WithTimeout(context.Background(), time.Duration(spec.Budget.WallMs)*time.Millisecond)
	}

	ar := &activeRun{cancel: cancel}
	enforcer := cost.NewBudgetEnforcer(spec.Budget)
	started := time.Now()

	sink := &engineSink{
		engine:   e,
		runID:    spec.RunID,
		enforcer: enforcer,
		active:   ar,
	}

	handle, err := ad.Start(runCtx, spec, sink)
	if err != nil {
		cancel()
		endEv, _ := events.NewEvent(spec.RunID, events.KindRunEnded, "", "", events.RunEndedPayload{
			Status: "failed",
			Error:  err.Error(),
		})
		_, _ = e.Store.AppendEvent(context.Background(), endEv, nil)
		return nil, err
	}
	ar.setHandle(handle)

	e.mu.Lock()
	e.active[spec.RunID] = ar
	e.mu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		defer cancel()
		defer func() {
			e.mu.Lock()
			delete(e.active, spec.RunID)
			e.mu.Unlock()
		}()

		outcome := handle.Wait()
		if reason := ar.getBudgetReason(); reason != "" {
			outcome.Status = "budget_exceeded"
			outcome.Error = reason
		}

		// Save a final checkpoint if running inside a git worktree.
		if useWorktree {
			evs, _ := e.Store.ListEvents(context.Background(), spec.RunID, 0)
			lastSeq := int64(len(evs))
			sha, ref, cpErr := e.Worktrees.Checkpoint(
				context.Background(), spec.Workdir, spec.RunID, lastSeq+1,
				fmt.Sprintf("harness checkpoint %s (%s)", spec.RunID, outcome.Status),
			)
			if cpErr == nil {
				cpEv, _ := events.NewEvent(spec.RunID, events.KindCheckpoint, "", outcome.ResumeHandle, events.CheckpointPayload{
					GitSHA:         sha,
					GitRef:         ref,
					BackendSession: outcome.ResumeHandle,
					Note:           "end-of-run checkpoint",
				})
				appended, _ := e.Store.AppendEvent(context.Background(), cpEv, nil)
				snap := enforcer.Snapshot()
				projBytes, _ := json.Marshal(snap)
				_ = e.Store.SaveCheckpoint(context.Background(), store.Checkpoint{
					RunID:          spec.RunID,
					Seq:            appended.Seq,
					GitSHA:         sha,
					BackendSession: outcome.ResumeHandle,
					Projection:     projBytes,
				})
			}
		} else if outcome.ResumeHandle != "" {
			// Persist session handle checkpoint even without a worktree.
			snap := enforcer.Snapshot()
			projBytes, _ := json.Marshal(snap)
			_ = e.Store.SaveCheckpoint(context.Background(), store.Checkpoint{
				RunID:          spec.RunID,
				Seq:            time.Now().UnixNano(),
				BackendSession: outcome.ResumeHandle,
				Projection:     projBytes,
			})
		}

		snap := enforcer.Snapshot()
		endEv, _ := events.NewEvent(spec.RunID, events.KindRunEnded, "", outcome.ResumeHandle, events.RunEndedPayload{
			Status:       outcome.Status,
			FinalText:    outcome.FinalText,
			ResumeHandle: outcome.ResumeHandle,
			Error:        outcome.Error,
			TotalCostUSD: snap.CostUSD,
			DurationMs:   time.Since(started).Milliseconds(),
		})
		_, _ = e.Store.AppendEvent(context.Background(), endEv, nil)
	}()

	return doneCh, nil
}

type engineSink struct {
	engine   *Engine
	runID    string
	enforcer *cost.BudgetEnforcer
	active   *activeRun
}

func (s *engineSink) Emit(ev events.Event, rawLine []byte) error {
	if ev.Kind == events.KindUsage {
		var u events.UsagePayload
		if err := json.Unmarshal(ev.Payload, &u); err == nil {
			exceeded, reason, snap := s.enforcer.Record(
				u.InputTokens, u.CachedInputTokens, u.OutputTokens, u.ReasoningTokens,
				u.CostUSD, u.CacheSavingsUSD,
			)
			u.CumulativeInput = snap.InputTokens
			u.CumulativeOutput = snap.OutputTokens
			u.CumulativeCostUSD = snap.CostUSD
			if updated, err := json.Marshal(u); err == nil {
				ev.Payload = updated
			}
			if _, err := s.engine.Store.AppendEvent(context.Background(), ev, rawLine); err != nil {
				return err
			}
			if exceeded {
				s.active.setBudgetExceeded(reason)
				_ = s.active.killHandle()
				s.active.cancel()
			}
			return nil
		}
	}
	_, err := s.engine.Store.AppendEvent(context.Background(), ev, rawLine)
	return err
}

func (s *engineSink) EmitRaw(rawLine []byte) error {
	_, err := s.engine.Store.AppendRawLine(context.Background(), s.runID, rawLine)
	return err
}
