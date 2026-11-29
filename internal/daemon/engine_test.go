package daemon

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

type fakeExpensiveAdapter struct {
	killed atomic.Bool
}

func (f *fakeExpensiveAdapter) ID() string              { return "fake" }
func (f *fakeExpensiveAdapter) Capabilities() adapter.Caps { return adapter.Caps{TokenUsage: true} }
func (f *fakeExpensiveAdapter) NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error) {
	return nil, "", nil
}

func (f *fakeExpensiveAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	done := make(chan adapter.RunOutcome, 1)
	h := &fakeHandle{adapter: f, done: done}

	go func() {
		// Emit a turn that costs $0.25 (exceeding $0.10 cap).
		ev, _ := events.NewEvent(spec.RunID, events.KindUsage, "", "turn-1", events.UsagePayload{
			Model:             "gpt-5.3-codex",
			InputTokens:       50_000,
			CachedInputTokens: 25_000,
			OutputTokens:      5_000,
			CostUSD:           0.25,
			CacheSavingsUSD:   0.045,
		})
		_ = sink.Emit(ev, []byte(`{"fake":true}`))

		// Wait briefly for Kill() to be invoked by the budget enforcer.
		select {
		case <-ctx.Done():
			done <- adapter.RunOutcome{Status: "cancelled", Error: ctx.Err().Error()}
		case <-time.After(500 * time.Millisecond):
			done <- adapter.RunOutcome{Status: "completed"}
		}
		close(done)
	}()

	return h, nil
}

type fakeHandle struct {
	adapter *fakeExpensiveAdapter
	done    chan adapter.RunOutcome
}

func (h *fakeHandle) Interrupt() error        { return nil }
func (h *fakeHandle) Kill() error             { h.adapter.killed.Store(true); return nil }
func (h *fakeHandle) ResumeHandle() string    { return "fake-session-1" }
func (h *fakeHandle) Wait() adapter.RunOutcome { return <-h.done }

func TestEngineHardBudgetEnforcementAndRPC(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	fake := &fakeExpensiveAdapter{}
	reg := adapter.NewRegistry()
	reg.Register(fake)

	eng := NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewServer(eng, "")
	callPipe := func(method string, params any, out any) error {
		c1, c2 := net.Pipe()
		go srv.ServeConn(ctx, c2)
		defer c1.Close()
		return CallConn(c1, method, params, out)
	}

	var health map[string]any
	if err := callPipe("health", nil, &health); err != nil {
		t.Fatalf("health RPC failed: %v", err)
	}
	if health["status"] != "ok" {
		t.Fatalf("health = %v, want status=ok", health)
	}

	var run store.RunSummary
	err = callPipe("run.start", map[string]any{
		"backend":     "fake",
		"prompt":      "expensive task",
		"no_worktree": true,
		"budget":      cost.Budget{MaxUSD: 0.10},
		"wait":        true,
	}, &run)
	if err != nil {
		t.Fatalf("run.start RPC: %v", err)
	}

	if !fake.killed.Load() {
		t.Fatalf("expected budget enforcer to kill adapter")
	}
	if run.Status != "budget_exceeded" {
		t.Fatalf("run.Status = %q, want budget_exceeded", run.Status)
	}

	var usage []store.ModelUsageSummary
	if err := callPipe("cost.summary", map[string]string{"run_id": run.RunID}, &usage); err != nil {
		t.Fatalf("cost.summary RPC: %v", err)
	}
	if len(usage) != 1 || usage[0].CostUSD < 0.24 {
		t.Fatalf("unexpected usage summary: %+v", usage)
	}

	filesEv, err := events.NewEvent(run.RunID, events.KindToolResult, "", "", events.ToolResultPayload{
		Files: []string{"z.go", "a.go"},
	})
	if err != nil {
		t.Fatalf("NewEvent files: %v", err)
	}
	if _, err := st.AppendEvent(ctx, filesEv, nil); err != nil {
		t.Fatalf("AppendEvent files: %v", err)
	}

	var files []string
	if err := callPipe("run.files", map[string]string{"run_id": run.RunID}, &files); err != nil {
		t.Fatalf("run.files RPC: %v", err)
	}
	wantFiles := []string{"a.go", "z.go"}
	if len(files) != len(wantFiles) {
		t.Fatalf("run.files = %v, want %v", files, wantFiles)
	}
	for i := range files {
		if files[i] != wantFiles[i] {
			t.Fatalf("run.files = %v, want %v", files, wantFiles)
		}
	}
}
