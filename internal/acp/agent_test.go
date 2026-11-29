package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

type mockAdapter struct{}

func (m *mockAdapter) ID() string              { return "mock" }
func (m *mockAdapter) Capabilities() adapter.Caps { return adapter.Caps{} }
func (m *mockAdapter) NormalizeLine(string, string, []byte) ([]events.Event, string, error) {
	return nil, "", nil
}
func (m *mockAdapter) Start(ctx context.Context, spec adapter.RunSpec, sink adapter.EventSink) (adapter.RunHandle, error) {
	done := make(chan adapter.RunOutcome, 1)
	go func() {
		ev, _ := events.NewEvent(spec.RunID, events.KindMsgFinal, "", "m1", events.MsgPayload{
			Role: "assistant", Text: "Hello from MyHarness ACP!",
		})
		_ = sink.Emit(ev, nil)
		done <- adapter.RunOutcome{Status: "completed", FinalText: "Hello from MyHarness ACP!"}
		close(done)
	}()
	return &mockHandle{done: done}, nil
}

type mockHandle struct{ done chan adapter.RunOutcome }

func (h *mockHandle) Interrupt() error        { return nil }
func (h *mockHandle) Kill() error             { return nil }
func (h *mockHandle) ResumeHandle() string    { return "" }
func (h *mockHandle) Wait() adapter.RunOutcome { return <-h.done }

func TestACPAgentInitializeSessionAndPrompt(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := adapter.NewRegistry()
	reg.Register(&mockAdapter{})
	eng := daemon.NewEngine(tmp, st, reg, cost.DefaultPriceTable())
	ag := NewAgent(eng, "mock", "local/myharness-sys1", 0.25)
	ag.UseRepoMap = false

	// 1. initialize + session/new
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"."}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := ag.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("ServeStdio init: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(lines))
	}
	var newResp struct {
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &newResp); err != nil || newResp.Result.SessionID == "" {
		t.Fatalf("invalid session/new response: %s", lines[1])
	}

	// 2. session/prompt -> expects session/update notification + end_turn result
	promptReq := `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + newResp.Result.SessionID + `","prompt":[{"type":"text","text":"Say hi"}]}}` + "\n"
	out.Reset()
	if err := ag.ServeStdio(context.Background(), strings.NewReader(promptReq), &out); err != nil {
		t.Fatalf("ServeStdio prompt: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "session/update") || !strings.Contains(got, "Hello from MyHarness ACP!") || !strings.Contains(got, "end_turn") {
		t.Fatalf("unexpected ACP prompt output:\n%s", got)
	}
}
