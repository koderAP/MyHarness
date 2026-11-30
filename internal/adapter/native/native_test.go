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
	"github.com/myharness/harness/internal/sys1"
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

func TestSys1PresetToolsMaskingAndConsecutiveFailEscalation(t *testing.T) {
	ws := t.TempDir()
	bigFile := filepath.Join(ws, "big.txt")
	if err := os.WriteFile(bigFile, []byte(strings.Repeat("alpha line content\n", 40)), 0o644); err != nil {
		t.Fatal(err)
	}

	step := 0
	var mu sync.Mutex
	var sawSys1Masked bool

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
			// Verify exact sys1 preset parameters on every step.
			if req.Temperature == nil || *req.Temperature != 0.0 {
				t.Errorf("step %d: expected temperature=0.0, got %v", cur, req.Temperature)
			}
			if req.MaxTokens != sys1.DefaultToolMaxTokens {
				t.Errorf("step %d: expected max_tokens=%d, got %d", cur, sys1.DefaultToolMaxTokens, req.MaxTokens)
			}
			if req.Messages[0].Content != sys1.ACISystemPrompt {
				t.Errorf("step %d: expected exact sys1 ACISystemPrompt", cur)
			}
			if len(req.Tools) != 5 {
				t.Errorf("step %d: expected 5 ACI tools, got %d", cur, len(req.Tools))
			}

			for _, m := range req.Messages {
				if m.Role == "tool" && strings.Contains(m.Content, "[observation masked:") && strings.Contains(m.Content, "lines from view; preview:") {
					sawSys1Masked = true
				}
			}

			var reply ChatMessage
			switch cur {
			case 1:
				reply = ChatMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Type: "function", Function: ToolCallFunction{Name: "view", Arguments: `{"path":"big.txt","start_line":1,"end_line":40}`}}}}
			case 2:
				reply = ChatMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "t2", Type: "function", Function: ToolCallFunction{Name: "search", Arguments: `{"pattern":"alpha"}`}}}}
			case 3:
				reply = ChatMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "t3", Type: "function", Function: ToolCallFunction{Name: "search", Arguments: `{"pattern":"line"}`}}}}
			case 4:
				// Consecutive failure #1 (non-existent file)
				reply = ChatMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "t4", Type: "function", Function: ToolCallFunction{Name: "view", Arguments: `{"path":"missing1.txt"}`}}}}
			case 5:
				// Consecutive failure #2 -> should abort cleanly for router escalation
				reply = ChatMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "t5", Type: "function", Function: ToolCallFunction{Name: "view", Arguments: `{"path":"missing2.txt"}`}}}}
			}

			body, _ := json.Marshal(map[string]any{
				"id": "sys1-test", "model": "myharness-sys1",
				"choices": []map[string]any{{"index": 0, "message": reply}},
				"usage":   map[string]any{"prompt_tokens": 500, "completion_tokens": 30},
			})
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	a := New(cost.DefaultPriceTable())
	a.BaseURL = "http://mock-sys1/v1"
	a.HTTPClient = client

	sink := &memorySink{}
	h, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:       "run-sys1-test",
		Workdir:     ws,
		Prompt:      "Inspect big.txt",
		Model:       sys1.PresetModel,
		Permissions: adapter.PermEditWorkspace,
	}, sink)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	outcome := h.Wait()
	if outcome.Status != "failed" || !strings.Contains(outcome.Error, "2 consecutive tool failures") {
		t.Fatalf("expected 2-consecutive-failure abort, got %+v", outcome)
	}
	if !sawSys1Masked {
		t.Fatalf("expected [observation masked: N lines from view; preview: ...] after 2 turns")
	}
}

func TestSearchLiteralFallbackAndViewEOF(t *testing.T) {
	ws := t.TempDir()
	src := "package cost\nfunc (b *BudgetEnforcer) Record() {}\n"
	if err := os.WriteFile(filepath.Join(ws, "budget.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &ToolExecutor{Workdir: ws, Permissions: adapter.PermReadOnly}

	// Unescaped Go signature with `(` and `*` must match via literal fallback!
	res := exec.execSearch("func (b *BudgetEnforcer) Record", "*.go")
	if res.Status != "completed" || !strings.Contains(res.Output, "budget.go:2:") {
		t.Fatalf("expected literal fallback match, got %+v", res)
	}
	// Full relative path as glob must also match (not just basename)!
	if err := os.MkdirAll(filepath.Join(ws, "internal", "cost"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "internal", "cost", "budget.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	resPath := exec.execSearch("BudgetEnforcer", "internal/cost/budget.go")
	if !strings.Contains(resPath.Output, "internal/cost/budget.go:2:") {
		t.Fatalf("expected relative path glob match, got %+v", resPath)
	}

	// view() on a small file must clearly indicate EOF.
	vres := exec.execView("budget.go", 1, 100)
	if !strings.Contains(vres.Output, "[EOF") {
		t.Fatalf("expected EOF marker in view output, got:\n%s", vres.Output)
	}
}

func TestFuzzyEditAndSemanticDoomLoop(t *testing.T) {
	ws := t.TempDir()
	src := "package demo\n\nfunc Greet() string {\n\treturn \"hi\"\n}\n"
	p := filepath.Join(ws, "greet.go")
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &ToolExecutor{Workdir: ws, Permissions: adapter.PermEditWorkspace}

	// Indentation differs (spaces instead of tab) — Aider-style whitespace-tolerant unique fallback should succeed!
	res := exec.execEdit("greet.go", "  return \"hi\"", "\treturn \"hello\"")
	if res.Status != "completed" || !strings.Contains(res.Output, "whitespace-tolerant fallback") {
		t.Fatalf("expected fuzzy edit success, got %+v", res)
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), `return "hello"`) {
		t.Fatalf("file not updated: %s", string(got))
	}

	// Semantic doom-loop detector catches 3x same error signature across different calls.
	det := NewLoopDetector(3)
	if det.ObserveError("failed", "undefined: Foo") {
		t.Fatalf("unexpected trigger at 1")
	}
	if det.ObserveError("failed", "undefined: Foo") {
		t.Fatalf("unexpected trigger at 2")
	}
	if !det.ObserveError("failed", "undefined: Foo") {
		t.Fatalf("expected semantic doom loop trigger at 3")
	}
}
