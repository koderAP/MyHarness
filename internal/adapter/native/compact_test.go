package native

import (
	"os"
	"strings"
	"testing"
)

func TestCompactHistoryAppendsUntilThresholdAndSpills(t *testing.T) {
	ws := t.TempDir()
	history := []ChatMessage{
		{Role: "system", Content: "You are a coding agent."},
		{Role: "user", Content: "Fix the bug in store.go"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: ToolCallFunction{Name: "view", Arguments: `{"path":"store.go"}`}}}},
		{Role: "tool", ToolCallID: "c1", Content: strings.Repeat("line of code\n", 120)},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c2", Type: "function", Function: ToolCallFunction{Name: "run", Arguments: `{"cmd":"go test ./..."}`}}}},
		{Role: "tool", ToolCallID: "c2", Content: "FAIL: TestStoreHashChain error mismatch\n" + strings.Repeat("log\n", 100)},
		{Role: "assistant", Content: "Found the root cause."},
		{Role: "user", Content: "Now patch it."},
		{Role: "assistant", Content: "Patching store.go now."},
		{Role: "user", Content: "Verify tests."},
	}

	// Below threshold -> strictly append-only (no mutation, preserves KV-cache prefix!).
	same, compacted, _ := CompactHistory(history, ws, "run-123", 3, CompactConfig{TriggerChars: 999999, KeepTail: 4})
	if compacted || len(same) != len(history) {
		t.Fatalf("expected no compaction below threshold")
	}

	// Above threshold -> single compaction checkpoint + disk spill.
	out, compacted, spillPath := CompactHistory(history, ws, "run-123", 5, CompactConfig{TriggerChars: 500, KeepTail: 4})
	if !compacted {
		t.Fatalf("expected compaction above threshold")
	}
	if spillPath == "" {
		t.Fatalf("expected evicted history spilled to disk")
	}
	if _, err := os.Stat(spillPath); err != nil {
		t.Fatalf("spill file missing: %v", err)
	}
	if out[0].Content != history[0].Content || out[1].Content != history[1].Content {
		t.Fatalf("static prefix [0..1] must stay immutable")
	}
	if !strings.Contains(out[2].Content, "<compaction_checkpoint") || !strings.Contains(out[2].Content, "TestStoreHashChain") {
		t.Fatalf("unexpected compaction checkpoint:\n%s", out[2].Content)
	}
	if len(out) >= len(history) {
		t.Fatalf("expected compacted history shorter than original (%d vs %d)", len(out), len(history))
	}
}
