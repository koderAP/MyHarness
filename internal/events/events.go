package events

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Kind identifies a canonical event in the append-only run log.
type Kind string

const (
	KindRunStarted  Kind = "run.started"
	KindMsgDelta    Kind = "msg.delta"
	KindMsgFinal    Kind = "msg.final"
	KindToolCall    Kind = "tool.call"
	KindToolResult  Kind = "tool.result"
	KindApprovalReq Kind = "approval.req"
	KindApprovalRes Kind = "approval.res"
	KindUsage       Kind = "usage"
	KindCheckpoint  Kind = "checkpoint"
	KindRunEnded    Kind = "run.ended"
)

// Event is a single canonical record in the append-only event store.
type Event struct {
	RunID      string          `json:"run_id"`
	Seq        int64           `json:"seq"`
	TsNs       int64           `json:"ts_ns"`
	Kind       Kind            `json:"kind"`
	Causation  string          `json:"causation,omitempty"`
	BackendRef string          `json:"backend_ref,omitempty"`
	PrevHash   string          `json:"prev_hash,omitempty"`
	Hash       string          `json:"hash,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

// ComputeHash derives a deterministic tamper-evident SHA-256 link for the event.
func (e *Event) ComputeHash(prevHash string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%d|%s|%s|%s|%s|",
		e.RunID, e.Seq, e.TsNs, e.Kind, e.Causation, e.BackendRef, prevHash)
	h.Write(e.Payload)
	return hex.EncodeToString(h.Sum(nil))
}

// NewEvent constructs a timestamped Event with JSON-encoded payload.
func NewEvent(runID string, kind Kind, causation, backendRef string, payload any) (Event, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Event{}, fmt.Errorf("marshal %s payload: %w", kind, err)
	}
	return Event{
		RunID:      runID,
		TsNs:       time.Now().UnixNano(),
		Kind:       kind,
		Causation:  causation,
		BackendRef: backendRef,
		Payload:    raw,
	}, nil
}

// RunStartedPayload records the initial parameters of a run.
type RunStartedPayload struct {
	TaskID      string  `json:"task_id"`
	ParentRunID string  `json:"parent_run_id,omitempty"`
	Backend     string  `json:"backend"`
	Model       string  `json:"model,omitempty"`
	Workdir     string  `json:"workdir"`
	Branch      string  `json:"branch,omitempty"`
	Prompt      string  `json:"prompt"`
	MaxUSD      float64 `json:"max_usd,omitempty"`
	MaxTokens   int64   `json:"max_tokens,omitempty"`
	WallMs      int64   `json:"wall_ms,omitempty"`
	ResumedFrom string  `json:"resumed_from,omitempty"`
}

// MsgPayload carries assistant or reasoning text deltas and final messages.
type MsgPayload struct {
	Role      string `json:"role,omitempty"` // assistant | reasoning | system
	Text      string `json:"text"`
	SessionID string `json:"session_id,omitempty"`
}

// ToolCallPayload records an agent invoking a tool or shell command.
type ToolCallPayload struct {
	CallID         string          `json:"call_id"`
	Name           string          `json:"name"`
	Args           json.RawMessage `json:"args,omitempty"`
	Command        string          `json:"command,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

// ToolResultPayload records the outcome of a tool call or file change.
type ToolResultPayload struct {
	CallID   string   `json:"call_id"`
	Name     string   `json:"name"`
	Output   string   `json:"output,omitempty"`
	ExitCode *int     `json:"exit_code,omitempty"`
	Status   string   `json:"status,omitempty"` // completed | failed | denied
	Files    []string `json:"files,omitempty"`
}

// UsagePayload records token consumption and priced USD cost for a model turn.
type UsagePayload struct {
	Model                string  `json:"model"`
	InputTokens          int64   `json:"input_tokens"`
	CachedInputTokens    int64   `json:"cached_input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	ReasoningTokens      int64   `json:"reasoning_output_tokens"`
	CostUSD              float64 `json:"cost_usd"`
	CacheSavingsUSD      float64 `json:"cache_savings_usd"`
	Estimated            bool    `json:"estimated,omitempty"`
	CumulativeInput      int64   `json:"cumulative_input,omitempty"`
	CumulativeOutput     int64   `json:"cumulative_output,omitempty"`
	CumulativeCostUSD    float64 `json:"cumulative_cost_usd,omitempty"`
}

// CheckpointPayload records a durable worktree + session snapshot.
type CheckpointPayload struct {
	GitSHA         string `json:"git_sha,omitempty"`
	GitRef         string `json:"git_ref,omitempty"`
	BackendSession string `json:"backend_session,omitempty"`
	Note           string `json:"note,omitempty"`
}

// RunEndedPayload records terminal run state.
type RunEndedPayload struct {
	Status       string  `json:"status"` // completed | failed | cancelled | budget_exceeded | interrupted
	FinalText    string  `json:"final_text,omitempty"`
	ResumeHandle string  `json:"resume_handle,omitempty"`
	Error        string  `json:"error,omitempty"`
	TotalCostUSD float64 `json:"total_cost_usd,omitempty"`
	DurationMs   int64   `json:"duration_ms,omitempty"`
}
