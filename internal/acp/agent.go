package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/repomap"
)

// Agent exposes MyHarness as a minimal Agent Client Protocol (ACP) stdio agent
// so Zed (`agent_servers`) and JetBrains (`~/.jetbrains/acp.json`) can attach directly.
type Agent struct {
	Engine         *daemon.Engine
	DefaultBackend string
	DefaultModel   string
	MaxUSD         float64
	UseRepoMap     bool

	mu       sync.Mutex
	sessions map[string]*sessionState
}

type sessionState struct {
	id         string
	cwd        string
	activeRun  string
	lastRunID  string
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// NewAgent constructs an ACP stdio agent backed by a MyHarness Engine.
func NewAgent(eng *daemon.Engine, backend, model string, maxUSD float64) *Agent {
	if backend == "" {
		backend = "native"
	}
	if model == "" {
		model = "local/myharness-sys1"
	}
	return &Agent{
		Engine:         eng,
		DefaultBackend: backend,
		DefaultModel:   model,
		MaxUSD:         maxUSD,
		UseRepoMap:     true,
		sessions:       make(map[string]*sessionState),
	}
}

// ServeStdio speaks ACP JSON-RPC 2.0 over newline-delimited stdio.
func (a *Agent) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var writeMu sync.Mutex
	send := func(msg rpcMsg) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		msg.JSONRPC = "2.0"
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	}

	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcMsg
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = send(rpcMsg{Error: &rpcErr{Code: -32700, Message: "parse error"}})
			continue
		}
		resp := a.handle(ctx, req, send)
		if req.ID != nil {
			resp.ID = req.ID
			if err := send(resp); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func (a *Agent) handle(ctx context.Context, req rpcMsg, send func(rpcMsg) error) rpcMsg {
	switch req.Method {
	case "initialize":
		return rpcMsg{
			Result: map[string]any{
				"protocolVersion": 1,
				"agentInfo": map[string]string{
					"name":    "myharness",
					"version": "0.1.0",
				},
				"agentCapabilities": map[string]any{
					"loadSession": false,
				},
			},
		}

	case "session/new":
		var p struct {
			Cwd string `json:"cwd"`
		}
		_ = json.Unmarshal(req.Params, &p)
		sid := "acp-" + uuid.NewString()[:8]
		a.mu.Lock()
		a.sessions[sid] = &sessionState{id: sid, cwd: p.Cwd}
		a.mu.Unlock()
		return rpcMsg{Result: map[string]any{"sessionId": sid}}

	case "session/cancel":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(req.Params, &p)
		a.mu.Lock()
		st := a.sessions[p.SessionID]
		activeRun := ""
		if st != nil {
			activeRun = st.activeRun
		}
		a.mu.Unlock()
		if activeRun != "" && a.Engine != nil {
			_ = a.Engine.CancelRun(activeRun)
		}
		return rpcMsg{Result: map[string]any{}}

	case "session/prompt":
		var p struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcMsg{Error: &rpcErr{Code: -32602, Message: err.Error()}}
		}
		var parts []string
		for _, blk := range p.Prompt {
			if blk.Text != "" {
				parts = append(parts, blk.Text)
			}
		}
		promptText := strings.TrimSpace(strings.Join(parts, "\n"))
		if promptText == "" {
			return rpcMsg{Error: &rpcErr{Code: -32602, Message: "empty prompt"}}
		}
		if a.UseRepoMap && a.Engine != nil {
			if rm, err := repomap.Generate(a.Engine.Workspace, repomap.DefaultMaxChars); err == nil && rm != "" {
				promptText = rm + "\n\nTask:\n" + promptText
			}
		}

		run, err := a.Engine.StartRun(ctx, daemon.StartRunRequest{
			Backend:     a.DefaultBackend,
			Model:       a.DefaultModel,
			Prompt:      promptText,
			Permissions: adapter.PermEditWorkspace,
			Budget:      cost.Budget{MaxUSD: a.MaxUSD},
			NoWorktree:  true,
		}, true)
		if err != nil {
			return rpcMsg{Error: &rpcErr{Code: -32000, Message: err.Error()}}
		}

		// Stream final agent message + cost summary back as an ACP session/update notification.
		finalText := extractFinalText(ctx, a.Engine, run.RunID)
		summary := fmt.Sprintf("%s\n\n[MyHarness: %s | %s | in=%d out=%d | $%.4f]",
			finalText, run.RunID, run.Model, run.InputTokens, run.OutputTokens, run.CostUSD)
		_ = send(rpcMsg{
			Method: "session/update",
			Params: mustMarshal(map[string]any{
				"sessionId": p.SessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]string{"type": "text", "text": summary},
				},
			}),
		})

		stopReason := "end_turn"
		if run.Status == "cancelled" {
			stopReason = "cancelled"
		}
		return rpcMsg{Result: map[string]any{"stopReason": stopReason}}

	default:
		return rpcMsg{Error: &rpcErr{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func extractFinalText(ctx context.Context, eng *daemon.Engine, runID string) string {
	evs, err := eng.Store.ListEvents(ctx, runID, 0)
	if err != nil {
		return ""
	}
	var last string
	for _, ev := range evs {
		if ev.Kind == events.KindMsgFinal {
			var mp events.MsgPayload
			if json.Unmarshal(ev.Payload, &mp) == nil && mp.Text != "" {
				last = mp.Text
			}
		}
	}
	return last
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
