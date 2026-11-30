package router

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/store"
)

func TestBestOfPicksCheapestPassingCandidate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Both native ($0) and codex ($0.20) succeed; BestOf must pick native ($0) as winner!
	reg := adapter.NewRegistry()
	reg.Register(&stubAdapter{id: "native", status: "completed", costUSD: 0.0})
	reg.Register(&stubAdapter{id: "codex", status: "completed", costUSD: 0.20})
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	cands, err := ParseCandidates("codex:gpt-5.3-codex,native:local/myharness-sys1")
	if err != nil || len(cands) != 2 {
		t.Fatalf("ParseCandidates: (%+v, %v)", cands, err)
	}

	res, err := RunBestOf(ctx, eng, "Fix helper", BestOfConfig{
		Candidates: cands,
		VerifyCmd:  "true",
		NoWorktree: true,
	})
	if err != nil {
		t.Fatalf("RunBestOf: %v", err)
	}
	if res.Winner == nil || res.Winner.Spec.Backend != "native" {
		t.Fatalf("expected cheapest passing winner=native, got %+v", res.Winner)
	}
	if res.TotalCostUSD < 0.19 {
		t.Fatalf("expected TotalCostUSD >= 0.20, got %.4f", res.TotalCostUSD)
	}
}
