package adapter

import (
	"context"
	"fmt"
	"sync"

	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/events"
)

// PermissionProfile controls the sandbox tier granted to a run.
type PermissionProfile string

const (
	PermReadOnly      PermissionProfile = "read-only"
	PermEditWorkspace PermissionProfile = "edit-workspace"
	PermEditExec      PermissionProfile = "edit+exec"
	PermFull          PermissionProfile = "full"
)

// Caps declares what a backend adapter supports.
type Caps struct {
	StreamingInput   bool `json:"streaming_input"`
	SoftInterrupt    bool `json:"soft_interrupt"`
	Fork             bool `json:"fork"`
	StructuredOutput bool `json:"structured_output"`
	TokenUsage       bool `json:"token_usage"`
	NativeUSD        bool `json:"native_usd"`
	Approvals        bool `json:"approvals"`
}

// RunSpec is the backend-agnostic specification for starting or resuming a run.
type RunSpec struct {
	TaskID           string            `json:"task_id"`
	RunID            string            `json:"run_id"`
	ParentRunID      string            `json:"parent_run_id,omitempty"`
	Workdir          string            `json:"workdir"`
	Prompt           string            `json:"prompt"`
	SystemAppend     string            `json:"system_append,omitempty"`
	Model            string            `json:"model,omitempty"`
	Budget           cost.Budget       `json:"budget"`
	Permissions      PermissionProfile `json:"permissions"`
	ResumeHandle     string            `json:"resume_handle,omitempty"`
	ReasoningEffort  string            `json:"reasoning_effort,omitempty"` // low | medium | high
	OutputSchemaPath string            `json:"output_schema_path,omitempty"`
	Images           []string          `json:"images,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
}

// RunOutcome is the terminal result of an adapter execution.
type RunOutcome struct {
	Status       string `json:"status"` // completed | failed | cancelled | budget_exceeded
	FinalText    string `json:"final_text,omitempty"`
	ResumeHandle string `json:"resume_handle,omitempty"`
	Error        string `json:"error,omitempty"`
}

// EventSink receives canonical events and raw backend lines from a running adapter.
type EventSink interface {
	Emit(ev events.Event, rawLine []byte) error
	EmitRaw(rawLine []byte) error
}

// RunHandle controls a live backend process.
type RunHandle interface {
	Interrupt() error
	Kill() error
	ResumeHandle() string
	Wait() RunOutcome
}

// AgentAdapter is the stable boundary implemented by every backend (Codex, Claude, Cursor, Native).
type AgentAdapter interface {
	ID() string
	Capabilities() Caps
	Start(ctx context.Context, spec RunSpec, sink EventSink) (RunHandle, error)
	// NormalizeLine converts a single raw NDJSON line into zero or more canonical events,
	// plus an optional backend session/resume handle discovered on that line.
	NormalizeLine(runID, model string, raw []byte) ([]events.Event, string, error)
}

// Registry maps adapter IDs to implementations.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]AgentAdapter
}

// NewRegistry creates an empty adapter registry.
func NewRegistry() *Registry {
	return &Registry{adapters: make(map[string]AgentAdapter)}
}

// Register adds an adapter to the registry.
func (r *Registry) Register(a AgentAdapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[a.ID()] = a
}

// Get retrieves an adapter by ID.
func (r *Registry) Get(id string) (AgentAdapter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[id]
	if !ok {
		return nil, fmt.Errorf("unknown backend adapter %q", id)
	}
	return a, nil
}

// List returns all registered adapter IDs.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.adapters))
	for id := range r.adapters {
		out = append(out, id)
	}
	return out
}
