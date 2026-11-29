package sys1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPresetAndRouteParsing(t *testing.T) {
	if !IsPreset("local/myharness-sys1") || !IsPreset("myharness-sys1") {
		t.Fatalf("expected IsPreset=true for sys1 model names")
	}
	if IsPreset("ollama/qwen3:4b") {
		t.Fatalf("expected IsPreset=false for qwen3:4b")
	}

	dec, err := ParseRouteDecision("```json\n{\"tier\":\"cheap-api\",\"reason\":\"touches 3 files\"}\n```")
	if err != nil {
		t.Fatalf("ParseRouteDecision: %v", err)
	}
	if dec.Tier != TierCheapAPI || dec.Reason != "touches 3 files" {
		t.Fatalf("unexpected decision: %+v", dec)
	}

	if _, err := ParseRouteDecision(`{"tier":"unknown","reason":"x"}`); err == nil {
		t.Fatalf("expected error on unknown tier")
	}
}

func TestClientClassifyAndACONCompression(t *testing.T) {
	var seenMaxTokens []int
	var seenSysPrompts []string

	c := NewClient("http://mock-sys1/v1")
	c.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req simpleChatReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode req: %v", err)
			}
			if req.Temperature != 0.0 {
				t.Errorf("temperature = %v, want 0.0", req.Temperature)
			}
			seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
			seenSysPrompts = append(seenSysPrompts, req.Messages[0].Content)

			var reply string
			if req.MaxTokens == 64 {
				reply = `{"tier":"local","reason":"single-file bug fix"}`
			} else {
				reply = "FAIL TestBudgetEnforcer (internal/cost/cost_test.go:42): expected breach at $0.11"
			}
			body, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": reply}}},
			})
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	dec, err := c.ClassifyTask(context.Background(), "Fix off-by-one in budget.go")
	if err != nil {
		t.Fatalf("ClassifyTask: %v", err)
	}
	if dec.Tier != TierLocal {
		t.Fatalf("tier = %s, want local", dec.Tier)
	}

	bulky := strings.Repeat("=== PASS TestOk\n", 400) + "FAIL TestBudgetEnforcer internal/cost/cost_test.go:42\n"
	compressed, err := c.CompressObservation(context.Background(), bulky)
	if err != nil {
		t.Fatalf("CompressObservation: %v", err)
	}
	if !strings.Contains(compressed, "TestBudgetEnforcer") || len(compressed) >= len(bulky) {
		t.Fatalf("unexpected compressed output: %q", compressed)
	}
	if len(seenMaxTokens) != 2 || seenMaxTokens[0] != 64 || seenMaxTokens[1] != 150 {
		t.Fatalf("seenMaxTokens = %v, want [64 150]", seenMaxTokens)
	}
	if seenSysPrompts[0] != RouterSystemPrompt || seenSysPrompts[1] != ACONSystemPrompt {
		t.Fatalf("system prompts did not match trained specs")
	}
}
