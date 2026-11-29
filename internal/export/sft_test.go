package export

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

func TestExportSFTWithObservationMasking(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	runID := "run-sft-1"
	start, _ := events.NewEvent(runID, events.KindRunStarted, "", "", events.RunStartedPayload{
		TaskID: "t1", Backend: "codex", Model: "gpt-5.3-codex", Workdir: "/tmp", Prompt: "Fix tests",
	})
	_, _ = st.AppendEvent(ctx, start, nil)

	// Add 3 tool calls where the first has bulky output so masking triggers when KeepRecent=1.
	for i, out := range []string{strings.Repeat("verbose log\n", 40), "short ok", "all tests pass"} {
		callID := "c" + string(rune('1'+i))
		tc, _ := events.NewEvent(runID, events.KindToolCall, "", callID, events.ToolCallPayload{
			CallID: callID, Name: "shell", Command: "go test ./...",
		})
		_, _ = st.AppendEvent(ctx, tc, nil)
		tr, _ := events.NewEvent(runID, events.KindToolResult, callID, callID, events.ToolResultPayload{
			CallID: callID, Name: "shell", Output: out, Status: "completed",
		})
		_, _ = st.AppendEvent(ctx, tr, nil)
	}

	final, _ := events.NewEvent(runID, events.KindMsgFinal, "", "", events.MsgPayload{
		Role: "assistant", Text: "Fixed the tests.",
	})
	_, _ = st.AppendEvent(ctx, final, nil)

	end, _ := events.NewEvent(runID, events.KindRunEnded, "", "", events.RunEndedPayload{
		Status: "completed", FinalText: "Fixed the tests.", TotalCostUSD: 0.02,
	})
	_, _ = st.AppendEvent(ctx, end, nil)

	var buf bytes.Buffer
	n, err := ExportSFT(ctx, st, &buf, Options{
		StatusFilter:  "completed",
		ApplyMasking:  true,
		KeepRecent:    1,
		MaskThreshold: 100,
	})
	if err != nil {
		t.Fatalf("ExportSFT: %v", err)
	}
	if n != 1 {
		t.Fatalf("exported = %d, want 1", n)
	}

	var rec SFTRecord
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal SFT record: %v", err)
	}
	if rec.Metadata.RunID != runID || rec.Metadata.MaskedChars <= 0 {
		t.Fatalf("unexpected metadata: %+v", rec.Metadata)
	}
	if len(rec.Tools) != 5 {
		t.Fatalf("expected 5 ACI tools, got %d", len(rec.Tools))
	}
}
