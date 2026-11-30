package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/sys1"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stubAdapter struct {
	id         string
	status     string
	costUSD    float64
	lastPrompt string
}

func (s *stubAdapter) ID() string              { return s.id }
func (s *stubAdapter) Capabilities() adapter.Caps { return adapter.Caps{} }
func (s *stubAdapter) NormalizeLine(string, string, []byte) ([]events.Event, string, error) {
	return nil, "", nil
}

func (s *stubAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	s.lastPrompt = spec.Prompt
	done := make(chan adapter.RunOutcome, 1)
	go func() {
		if s.costUSD > 0 {
			ev, _ := events.NewEvent(spec.RunID, events.KindUsage, "", "t1", events.UsagePayload{
				Model: s.id + "-model", InputTokens: 1000, OutputTokens: 200, CostUSD: s.costUSD,
			})
			_ = sink.Emit(ev, nil)
		}
		done <- adapter.RunOutcome{Status: s.status, FinalText: "done from " + s.id}
		close(done)
	}()
	return &stubHandle{done: done}, nil
}

type stubHandle struct{ done chan adapter.RunOutcome }

func (h *stubHandle) Interrupt() error        { return nil }
func (h *stubHandle) Kill() error             { return nil }
func (h *stubHandle) ResumeHandle() string    { return "" }
func (h *stubHandle) Wait() adapter.RunOutcome { return <-h.done }

func TestClassify(t *testing.T) {
	if got := Classify("Explain how BudgetEnforcer works"); got != ClassQuestion {
		t.Fatalf("got %s, want question", got)
	}
	if got := Classify("Fix panic in store.go"); got != ClassDebug {
		t.Fatalf("got %s, want debug", got)
	}
	if got := Classify("Refactor entire repo event schema"); got != ClassMultiFile {
		t.Fatalf("got %s, want multi-file", got)
	}
}

func TestRouterLocalSuccessAndEscalation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Case 1: System 1 succeeds -> zero escalation, $0.0000 cost.
	localOK := &stubAdapter{id: "native", status: "completed", costUSD: 0}
	frontier := &stubAdapter{id: "codex", status: "completed", costUSD: 0.15}
	reg := adapter.NewRegistry()
	reg.Register(localOK)
	reg.Register(frontier)
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	res1, err := Run(ctx, eng, "Explain how store.go works", Config{
		LocalBackend:    "native",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run local ok: %v", err)
	}
	if res1.Escalated || res1.TotalCostUSD != 0 || res1.FinalRun.Backend != "native" {
		t.Fatalf("expected $0 local completion without escalation, got %+v", res1)
	}

	// Case 2: System 1 fails -> automatic escalation to System 2 with compact handoff + ParentRunID.
	localFail := &stubAdapter{id: "native", status: "failed", costUSD: 0}
	reg.Register(localFail)
	res2, err := Run(ctx, eng, "Fix race in engine.go", Config{
		LocalBackend:    "native",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run escalation: %v", err)
	}
	if !res2.Escalated || res2.FinalRun.Backend != "codex" {
		t.Fatalf("expected escalation to codex, got %+v", res2)
	}
	if res2.FinalRun.ParentRunID != res2.LocalRun.RunID {
		t.Fatalf("ParentRunID = %q, want %q", res2.FinalRun.ParentRunID, res2.LocalRun.RunID)
	}
	if !strings.Contains(frontier.lastPrompt, "[MyHarness System-1 -> System-2 Handoff]") {
		t.Fatalf("expected structured handoff in escalated prompt, got: %s", frontier.lastPrompt)
	}
}

func TestRouterSys1PreHooksAndACONCompression(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Sys1 router returns cheap-api -> routes directly to CheapModel without calling local.
	localStub := &stubAdapter{id: "native", status: "completed", costUSD: 0}
	cloudStub := &stubAdapter{id: "codex", status: "completed", costUSD: 0.02}
	reg := adapter.NewRegistry()
	reg.Register(localStub)
	reg.Register(cloudStub)
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	s1 := sys1.NewClient("http://mock-sys1/v1")
	s1.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				MaxTokens int `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			reply := `{"tier":"cheap-api","reason":"2-file feature"}`
			if req.MaxTokens == 150 {
				reply = "FAIL TestFoo (foo_test.go:12): expected 4 got 3"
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

	res1, err := Run(ctx, eng, "Add caching flag across 2 files", Config{
		UseSys1Router:   true,
		Sys1Client:      s1,
		CheapBackend:    "codex",
		CheapModel:      "gpt-5-mini",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run cheap-api: %v", err)
	}
	if res1.Tier != sys1.TierCheapAPI || !res1.Escalated || res1.LocalRun != nil {
		t.Fatalf("expected direct cheap-api route, got %+v", res1)
	}

	// 2. Local completes but --verify fails with >4KB log -> ACON compresses before cloud handoff.
	res2, err := Run(ctx, eng, "Fix unit test", Config{
		AlwaysTryLocal:  true,
		UseACON:         true,
		Sys1Client:      s1,
		VerifyCmd:       "python3 -c 'print(\"x\"*5000); raise SystemExit(1)'",
		EscalateBackend: "codex",
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run ACON: %v", err)
	}
	if !res2.ACONCompressed {
		t.Fatalf("expected ACONCompressed=true on >4KB verify failure")
	}
	if !strings.Contains(cloudStub.lastPrompt, "[ACON compressed failure]") || !strings.Contains(cloudStub.lastPrompt, "TestFoo") {
		t.Fatalf("expected ACON compressed output in handoff prompt, got: %s", cloudStub.lastPrompt)
	}
}

func TestRouterDecisionModelLaya(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test")
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var capturedSpec adapter.RunSpec
	stub := &captureSpecAdapter{id: "codex", onStart: func(s adapter.RunSpec) { capturedSpec = s }}
	reg := adapter.NewRegistry()
	reg.Register(stub)
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())

	decClient := &DecisionClient{
		BaseURL: "http://mock-laya.local",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := `{"tier":"cheap-api","read_only":true,"effort":"low","confidence":0.94,"model":"laya","latency_ms":18.4,"reason":"laya(cheap-api, read_only=true, effort=low, 18ms)"}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	res, err := Run(ctx, eng, "What changes should I make to paper/ieee.pdf for arXiv?", Config{
		EscalateBackend: "codex",
		CheapModel:      "gpt-5-mini",
		DecisionClient:  decClient,
		NoWorktree:      true,
	})
	if err != nil {
		t.Fatalf("Run with Laya decision router failed: %v", err)
	}
	if res.RouterModel != "laya" || !res.ReadOnly || res.Effort != "low" || res.Tier != sys1.TierCheapAPI {
		t.Fatalf("unexpected RouteResult: %+v", res)
	}
	if capturedSpec.Model != "gpt-5-mini" || capturedSpec.Permissions != adapter.PermReadOnly || capturedSpec.ReasoningEffort != "low" {
		t.Fatalf("unexpected RunSpec passed to backend: model=%q perm=%q effort=%q", capturedSpec.Model, capturedSpec.Permissions, capturedSpec.ReasoningEffort)
	}
}

type captureSpecAdapter struct {
	id      string
	onStart func(adapter.RunSpec)
}

func (c *captureSpecAdapter) ID() string              { return c.id }
func (c *captureSpecAdapter) Capabilities() adapter.Caps { return adapter.Caps{} }
func (c *captureSpecAdapter) NormalizeLine(string, string, []byte) ([]events.Event, string, error) {
	return nil, "", nil
}
func (c *captureSpecAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	if c.onStart != nil {
		c.onStart(spec)
	}
	done := make(chan adapter.RunOutcome, 1)
	done <- adapter.RunOutcome{Status: "completed", FinalText: "ok"}
	close(done)
	return &stubHandle{done: done}, nil
}
