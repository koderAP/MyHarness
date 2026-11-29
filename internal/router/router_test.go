package router

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

type stubAdapter struct {
	id         string
	status     string
	costUSD    float64
	lastPrompt string
}

func (s *stubAdapter) ID() string              { return s.id }
func (s *stubAdapter) Capabilities() adapter.Caps { return adapter.Caps{} }
func (s *stubAdapter) NormalizeLine(string, string, []byte) ([]events.Event, string, error) {
	return nil, "", nil
}

func (s *stubAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	s.lastPrompt = spec.Prompt
	done := make(chan adapter.RunOutcome, 1)
	go func() {
		if s.costUSD > 0 {
			ev, _ := events.NewEvent(spec.RunID, events.KindUsage, "", "t1", events.UsagePayload{
				Model: s.id + "-model", InputTokens: 1000, OutputTokens: 200, CostUSD: s.costUSD,
			})
			_ = sink.Emit(ev, nil)
		}
		done <- adapter.RunOutcome{Status: s.status, FinalText: "done from " + s.id}
		close(done)
	}()
	return &stubHandle{done: done}, nil
}

type stubHandle struct{ done chan adapter.RunOutcome }

func (h *stubHandle) Interrupt() error        { return nil }
func (h *stubHandle) Kill() error             { return nil }
func (h *stubHandle) ResumeHandle() string    { return "" }
func (h *stubHandle) Wait() adapter.RunOutcome { return <-h.done }

func TestClassify(t *testing.T) {
	if got := Classify("Explain how BudgetEnforcer works"); got != ClassQuestion {
		t.Fatalf("got %s, want question", got)
	}
	if got := Classify("Fix panic in store.go"); got != ClassDebug {
		t.Fatalf("got %s, want debug", got)
	}
	if got := Classify("Refactor entire repo event schema"); got != ClassMultiFile {
		t.Fatalf("got %s, want multi-file", got)
	}
}

func TestRouterLocalSuccessAndEscalation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Case 1: System 1 succeeds -> zero escalation, $0.0000 cost.
	localOK := &stubAdapter{id: "native", status: "completed", costUSD: 0}
	frontier := &stubAdapter{id: "codex", status: "completed", costUSD: 0.15}
	reg := adapter.NewRegistry()
	reg.Register(localOK)
	reg.Register(frontier)
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	res1, err := Run(ctx, eng, "Explain how store.go works", Config{
		LocalBackend:    "native",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run local ok: %v", err)
	}
	if res1.Escalated || res1.TotalCostUSD != 0 || res1.FinalRun.Backend != "native" {
		t.Fatalf("expected $0 local completion without escalation, got %+v", res1)
	}

	// Case 2: System 1 fails -> automatic escalation to System 2 with compact handoff + ParentRunID.
	localFail := &stubAdapter{id: "native", status: "failed", costUSD: 0}
	reg.Register(localFail)
	res2, err := Run(ctx, eng, "Fix race in engine.go", Config{
		LocalBackend:    "native",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run escalation: %v", err)
	}
	if !res2.Escalated || res2.FinalRun.Backend != "codex" {
		t.Fatalf("expected escalation to codex, got %+v", res2)
	}
	if res2.FinalRun.ParentRunID != res2.LocalRun.RunID {
		t.Fatalf("ParentRunID = %q, want %q", res2.FinalRun.ParentRunID, res2.LocalRun.RunID)
	}
	if !strings.Contains(frontier.lastPrompt, "[MyHarness System-1 -> System-2 Handoff]") {
		t.Fatalf("expected structured handoff in escalated prompt, got: %s", frontier.lastPrompt)
	}
}
