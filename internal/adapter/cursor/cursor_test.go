package cursor

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"

	"github.com/myharness/harness/internal/events"
)

func TestCursorGoldenNormalization(t *testing.T) {
	f, err := os.Open("testdata/sample_run.jsonl")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	a := New()
	var collected []events.Event
	var sessionID string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		evs, sid, err := a.NormalizeLine("run-cursor-golden", "composer-2", sc.Bytes())
		if err != nil {
			t.Fatalf("NormalizeLine: %v", err)
		}
		if sid != "" {
			sessionID = sid
		}
		collected = append(collected, evs...)
	}

	if sessionID != "sess-cursor-001" {
		t.Fatalf("sessionID = %q, want sess-cursor-001", sessionID)
	}

	wantKinds := []events.Kind{
		events.KindMsgDelta,   // system/init
		events.KindToolCall,   // write started
		events.KindToolResult, // write completed
		events.KindMsgFinal,   // assistant
		events.KindMsgFinal,   // result
	}
	if len(collected) != len(wantKinds) {
		t.Fatalf("got %d events, want %d", len(collected), len(wantKinds))
	}
	for i, wk := range wantKinds {
		if collected[i].Kind != wk {
			t.Fatalf("event[%d].Kind = %s, want %s", i, collected[i].Kind, wk)
		}
	}

	var tr events.ToolResultPayload
	if err := json.Unmarshal(collected[2].Payload, &tr); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	if len(tr.Files) != 1 || tr.Files[0] != "internal/cost/pricing.go" {
		t.Fatalf("files = %v, want [internal/cost/pricing.go]", tr.Files)
	}
}
