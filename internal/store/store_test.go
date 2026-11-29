package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/myharness/harness/internal/events"
)

func TestStoreAppendProjectionsAndRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "harness.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	runID := "run-001"
	startEv, _ := events.NewEvent(runID, events.KindRunStarted, "", "", events.RunStartedPayload{
		TaskID:    "task-1",
		Backend:   "codex",
		Model:     "gpt-5.3-codex",
		Workdir:   "/tmp/wt",
		Branch:    "harness/task-1/run-001",
		Prompt:    "fix bug",
		MaxUSD:    0.50,
		MaxTokens: 50000,
	})
	if _, err := st.AppendEvent(ctx, startEv, nil); err != nil {
		t.Fatalf("AppendEvent start: %v", err)
	}

	usageEv, _ := events.NewEvent(runID, events.KindUsage, "", "turn-1", events.UsagePayload{
		Model:             "gpt-5.3-codex",
		InputTokens:       10000,
		CachedInputTokens: 8000,
		OutputTokens:      500,
		ReasoningTokens:   200,
		CostUSD:           0.012,
		CacheSavingsUSD:   0.014,
	})
	if _, err := st.AppendEvent(ctx, usageEv, []byte(`{"type":"turn.completed"}`)); err != nil {
		t.Fatalf("AppendEvent usage: %v", err)
	}

	// Verify hash chain
	ok, err := st.VerifyHashChain(ctx, runID)
	if err != nil || !ok {
		t.Fatalf("VerifyHashChain = (%v, %v), want (true, nil)", ok, err)
	}

	// Verify projections
	run, err := st.GetRun(ctx, runID)
	if err != nil || run == nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Status != "running" || run.InputTokens != 10000 || run.CachedInputTokens != 8000 {
		t.Fatalf("unexpected run projection: %+v", run)
	}

	// Simulate daemon crash recovery
	orphans, err := st.MarkOrphanedRunsInterrupted(ctx)
	if err != nil {
		t.Fatalf("MarkOrphanedRunsInterrupted: %v", err)
	}
	if len(orphans) != 1 || orphans[0] != runID {
		t.Fatalf("orphans = %v, want [%s]", orphans, runID)
	}
	run, _ = st.GetRun(ctx, runID)
	if run.Status != "interrupted" {
		t.Fatalf("status after recovery = %q, want interrupted", run.Status)
	}

	// Save & load checkpoint
	if err := st.SaveCheckpoint(ctx, Checkpoint{
		RunID:          runID,
		Seq:            2,
		GitSHA:         "abc123",
		BackendSession: "thread-xyz",
		Projection:     json.RawMessage(`{"cost_usd":0.012}`),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	cp, err := st.LatestCheckpoint(ctx, runID)
	if err != nil || cp == nil || cp.BackendSession != "thread-xyz" {
		t.Fatalf("LatestCheckpoint = (%+v, %v)", cp, err)
	}

	// Rebuild projection deterministically
	if err := st.RebuildRunProjection(ctx, runID); err != nil {
		t.Fatalf("RebuildRunProjection: %v", err)
	}
	run2, _ := st.GetRun(ctx, runID)
	if run2.CostUSD != run.CostUSD || run2.Status != "interrupted" {
		t.Fatalf("rebuilt run mismatch: %+v vs %+v", run2, run)
	}
}

func TestListFilesTouchedReturnsPathsOrderedByPath(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	for _, files := range [][]string{{"zeta.go", "alpha.go"}, {"middle.go", "alpha.go"}} {
		ev, err := events.NewEvent("run-001", events.KindToolResult, "", "", events.ToolResultPayload{Files: files})
		if err != nil {
			t.Fatalf("NewEvent: %v", err)
		}
		if _, err := st.AppendEvent(ctx, ev, nil); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	files, err := st.ListFilesTouched(ctx, "run-001")
	if err != nil {
		t.Fatalf("ListFilesTouched: %v", err)
	}
	want := []string{"alpha.go", "middle.go", "zeta.go"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("ListFilesTouched = %v, want %v", files, want)
	}
}
