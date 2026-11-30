package swarm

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

type mockAdapter struct {
	id      string
	costUSD float64
}

func (m *mockAdapter) ID() string              { return m.id }
func (m *mockAdapter) Capabilities() adapter.Caps { return adapter.Caps{} }
func (m *mockAdapter) NormalizeLine(string, string, []byte) ([]events.Event, string, error) {
	return nil, "", nil
}

func (m *mockAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	done := make(chan adapter.RunOutcome, 1)
	go func() {
		ev, _ := events.NewEvent(spec.RunID, events.KindMsgFinal, "", "t1", events.MsgPayload{
			Role: "assistant",
			Text: "findings for: " + spec.Prompt[:min(40, len(spec.Prompt))],
		})
		_ = sink.Emit(ev, nil)
		uev, _ := events.NewEvent(spec.RunID, events.KindUsage, "", "t1", events.UsagePayload{
			Model: "mock-model", InputTokens: 500, OutputTokens: 100, CostUSD: m.costUSD,
		})
		_ = sink.Emit(uev, nil)
		done <- adapter.RunOutcome{Status: "completed", FinalText: "ok"}
		close(done)
	}()
	return &mockHandle{done: done}, nil
}

type mockHandle struct{ done chan adapter.RunOutcome }

func (h *mockHandle) Interrupt() error        { return nil }
func (h *mockHandle) Kill() error             { return nil }
func (h *mockHandle) ResumeHandle() string    { return "" }
func (h *mockHandle) Wait() adapter.RunOutcome { return <-h.done }

func TestSwarmTwoPhaseExploreAndCode(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := adapter.NewRegistry()
	reg.Register(&mockAdapter{id: "codex", costUSD: 0.05})
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	res, err := Run(ctx, eng, Config{
		Goal:            "Harden error handling in internal/store",
		ExplorerBackend: "codex",
		CoderBackend:    "codex",
		MaxTotalUSD:     0.50,
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Swarm Run failed: %v", err)
	}
	if len(res.Explorers) != 2 || len(res.Workers) != 1 {
		t.Fatalf("expected 2 explorers + 1 coder, got %d + %d", len(res.Explorers), len(res.Workers))
	}
	if len(res.Blackboard) < 3 {
		t.Fatalf("expected 3 blackboard posts, got %d", len(res.Blackboard))
	}
	if !strings.Contains(res.Workers[0].Run.Prompt, "<swarm_blackboard>") {
		t.Fatalf("coder prompt did not receive explorer blackboard context")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
