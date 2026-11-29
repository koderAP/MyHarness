package claude

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
)

func TestClaudeGoldenNormalization(t *testing.T) {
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
		evs, sid, err := a.NormalizeLine("run-claude-golden", "claude-sonnet-4-6", sc.Bytes())
		if err != nil {
			t.Fatalf("NormalizeLine: %v", err)
		}
		if sid != "" {
			sessionID = sid
		}
		collected = append(collected, evs...)
	}

	if sessionID != "sess-claude-001" {
		t.Fatalf("sessionID = %q, want sess-claude-001", sessionID)
	}

	wantKinds := []events.Kind{
		events.KindMsgDelta,   // system/init
		events.KindToolCall,   // tool_use Bash
		events.KindToolResult, // tool_result
		events.KindMsgFinal,   // result text
		events.KindUsage,      // result usage
	}
	if len(collected) != len(wantKinds) {
		t.Fatalf("got %d events, want %d", len(collected), len(wantKinds))
	}
	for i, wk := range wantKinds {
		if collected[i].Kind != wk {
			t.Fatalf("event[%d].Kind = %s, want %s", i, collected[i].Kind, wk)
		}
	}

	var usage events.UsagePayload
	if err := json.Unmarshal(collected[len(collected)-1].Payload, &usage); err != nil {
		t.Fatalf("unmarshal usage: %v", err)
	}
	if math.Abs(usage.CostUSD-0.0315) > 1e-9 {
		t.Fatalf("CostUSD = %.6f, want 0.0315 (native total_cost_usd)", usage.CostUSD)
	}
	if usage.InputTokens != 25000 || usage.CachedInputTokens != 20000 {
		t.Fatalf("unexpected tokens: %+v", usage)
	}
	if usage.CacheSavingsUSD <= 0 {
		t.Fatalf("expected positive cache savings, got %.6f", usage.CacheSavingsUSD)
	}
}
