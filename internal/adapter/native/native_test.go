package native

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/sandbox"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type memorySink struct {
	mu     sync.Mutex
	events []events.Event
}

func (m *memorySink) Emit(ev events.Event, raw []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
	return nil
}

func (m *memorySink) EmitRaw(raw []byte) error { return nil }

func TestNativeLoopEndToEndWithSyntaxGuardrailAndSpill(t *testing.T) {
	ws := t.TempDir()
	goFile := filepath.Join(ws, "calc.go")
	if err := os.WriteFile(goFile, []byte("package calc\n\nfunc Add(a, b int) int { return a - b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	step := 0
	var mu sync.Mutex
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			step++
			cur := step
			mu.Unlock()

			var req chatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode req: %v", err)
			}

			var reply ChatMessage
			switch cur {
			case 1:
				// Step 1: search for Add
				reply = ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID: "tc_1", Type: "function",
						Function: ToolCallFunction{Name: "search", Arguments: `{"pattern":"func Add"}`},
					}},
				}
			case 2:
				// Step 2: attempt a syntax-breaking Go edit (should be rejected by guardrail!)
				reply = ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID: "tc_2", Type: "function",
						Function: ToolCallFunction{
							Name:      "edit",
							Arguments: `{"path":"calc.go","old_text":"return a - b","new_text":"return a + + +"}`,
						},
					}},
				}
			case 3:
				// Verify the syntax rejection error was fed back to the model.
				last := req.Messages[len(req.Messages)-1]
				if !strings.Contains(last.Content, "edit rejected by syntax check") {
					t.Errorf("expected syntax rejection in tool output, got: %s", last.Content)
				}
				// Step 3: apply valid edit
				reply = ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID: "tc_3", Type: "function",
						Function: ToolCallFunction{
							Name:      "edit",
							Arguments: `{"path":"calc.go","old_text":"return a - b","new_text":"return a + b"}`,
						},
					}},
				}
			case 4:
				// Step 4: submit
				reply = ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID: "tc_4", Type: "function",
						Function: ToolCallFunction{
							Name:      "submit",
							Arguments: `{"summary":"Fixed Add() in calc.go."}`,
						},
					}},
				}
			}

			body, _ := json.Marshal(map[string]any{
				"id":    "chatcmpl-test",
				"model": "qwen3:8b",
				"choices": []map[string]any{{
					"index":         0,
					"finish_reason": "tool_calls",
					"message":       reply,
				}},
				"usage": map[string]any{
					"prompt_tokens":     1200,
					"completion_tokens": 80,
				},
			})
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	a := New(cost.DefaultPriceTable())
	a.BaseURL = "http://local-mock/v1"
	a.HTTPClient = client

	sink := &memorySink{}
	h, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:       "run-native-1",
		Workdir:     ws,
		Prompt:      "Fix Add in calc.go",
		Model:       "ollama/qwen3:8b",
		Permissions: adapter.PermEditWorkspace,
	}, sink)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	outcome := h.Wait()
	if outcome.Status != "completed" {
		t.Fatalf("outcome = %+v, want completed", outcome)
	}
	if !strings.Contains(outcome.FinalText, "Fixed Add()") {
		t.Fatalf("FinalText = %q", outcome.FinalText)
	}

	got, err := os.ReadFile(goFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "return a + b") {
		t.Fatalf("calc.go not updated: %s", string(got))
	}

	// Verify local model usage was priced at $0.0000.
	usageCount := 0
	for _, ev := range sink.events {
		if ev.Kind == events.KindUsage {
			usageCount++
			var u events.UsagePayload
			_ = json.Unmarshal(ev.Payload, &u)
			if u.CostUSD != 0 {
				t.Fatalf("expected $0 cost for ollama/qwen3:8b, got $%.6f", u.CostUSD)
			}
		}
	}
	if usageCount != 4 {
		t.Fatalf("usageCount = %d, want 4", usageCount)
	}
}

func TestObservationMaskingAndLoopDetector(t *testing.T) {
	big := strings.Repeat("line of verbose output\n", 40) // > 900 chars
	history := []ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "task"},
		{Role: "tool", Name: "run", Content: big},
		{Role: "tool", Name: "view", Content: big},
		{Role: "tool", Name: "search", Content: "short hit"},
		{Role: "tool", Name: "view", Content: big},
	}

	masked, saved := MaskObservations(history, MaskConfig{KeepRecentToolOutputs: 2, ThresholdChars: 200})
	if saved <= 0 {
		t.Fatalf("expected positive saved chars, got %d", saved)
	}
	if !strings.Contains(masked[2].Content, "[observation masked:") {
		t.Fatalf("expected old tool output #2 to be masked, got: %s", masked[2].Content)
	}
	if !strings.Contains(masked[3].Content, "[observation masked:") {
		t.Fatalf("expected old tool output #3 to be masked, got: %s", masked[3].Content)
	}
	// Newest 2 tool outputs must stay verbatim.
	if masked[5].Content != big {
		t.Fatalf("expected newest tool output to remain verbatim")
	}

	det := NewLoopDetector(3)
	if det.Observe("search", `{"pattern":"x"}`) {
		t.Fatalf("should not trigger on 1st call")
	}
	if det.Observe("search", `{"pattern":"x"}`) {
		t.Fatalf("should not trigger on 2nd call")
	}
	if !det.Observe("search", `{"pattern":"x"}`) {
		t.Fatalf("should trigger on 3rd identical call")
	}
}

func TestOutputSpillingAndSeatbeltProfile(t *testing.T) {
	ws := t.TempDir()
	exec := &ToolExecutor{Workdir: ws, Permissions: adapter.PermEditWorkspace}
	huge := strings.Repeat("0123456789", 600) // 6000 chars > 4000 threshold
	out := exec.maybeSpillOutput(huge)
	if !strings.Contains(out, ".harness/blobs/") {
		t.Fatalf("expected output to spill to .harness/blobs/, got len=%d", len(out))
	}

	prof := sandbox.BuildSeatbeltProfile(sandbox.ModeWorkspaceOnly, ws)
	if !strings.Contains(prof, "(deny file-write*)") || !strings.Contains(prof, "(deny network-outbound)") {
		t.Fatalf("unexpected seatbelt profile:\n%s", prof)
	}
}
