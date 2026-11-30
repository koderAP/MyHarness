package codex

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
)

func TestCodexGoldenNormalization(t *testing.T) {
	f, err := os.Open("testdata/sample_run.jsonl")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	a := New(cost.DefaultPriceTable())
	var collected []events.Event
	var sessionID string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		evs, sid, err := a.NormalizeLine("run-golden", "gpt-5.3-codex", sc.Bytes())
		if err != nil {
			t.Fatalf("NormalizeLine error: %v", err)
		}
		if sid != "" {
			sessionID = sid
		}
		collected = append(collected, evs...)
	}

	if sessionID != "019a-codex-thread-001" {
		t.Fatalf("sessionID = %q, want 019a-codex-thread-001", sessionID)
	}

	wantKinds := []events.Kind{
		events.KindMsgDelta,   // thread.started
		events.KindMsgDelta,   // reasoning
		events.KindToolCall,   // command_execution started
		events.KindToolResult, // command_execution completed
		events.KindToolResult, // file_change
		events.KindMsgFinal,   // agent_message
		events.KindUsage,      // turn.completed
	}
	if len(collected) != len(wantKinds) {
		t.Fatalf("got %d events, want %d", len(collected), len(wantKinds))
	}
	for i, wk := range wantKinds {
		if collected[i].Kind != wk {
			t.Fatalf("event[%d].Kind = %s, want %s", i, collected[i].Kind, wk)
		}
	}

	// Verify usage pricing: 25k input (20k cached, 5k uncached) + 1.2k output on gpt-5.3-codex
	// uncached = 0.005 * 2.00 = 0.010
	// cached   = 0.020 * 0.20 = 0.004
	// output   = 0.0012 * 12.00 = 0.0144
	// total    = 0.0284
	var usage events.UsagePayload
	if err := json.Unmarshal(collected[len(collected)-1].Payload, &usage); err != nil {
		t.Fatalf("unmarshal usage: %v", err)
	}
	if math.Abs(usage.CostUSD-0.0284) > 1e-9 {
		t.Fatalf("CostUSD = %.6f, want 0.0284", usage.CostUSD)
	}
	if usage.CacheSavingsUSD <= 0 {
		t.Fatalf("expected positive cache savings, got %.6f", usage.CacheSavingsUSD)
	}
}

func TestCodexBuildArgsResumeOrder(t *testing.T) {
	a := New(nil)
	args := a.BuildArgs(adapter.RunSpec{
		ResumeHandle: "01a22b51-f25b-75e1-a0b3-7daf4f9b29d8",
		Model:        "gpt-5.3-codex",
		Images:       []string{"/tmp/fig.png"},
		Prompt:       "move it to main folder",
	})
	want := []string{
		"exec", "resume", "--json", "--skip-git-repo-check", "--all",
		"-m", "gpt-5.3-codex",
		"-i", "/tmp/fig.png",
		"01a22b51-f25b-75e1-a0b3-7daf4f9b29d8",
		"move it to main folder",
	}
	if len(args) != len(want) {
		t.Fatalf("got args %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("arg[%d] = %q, want %q (all=%v)", i, args[i], want[i], args)
		}
	}
}
