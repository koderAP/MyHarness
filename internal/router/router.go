package router

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/pipeline"
	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/sys1"
)

// TaskClass categorizes an incoming prompt for cost-aware tier selection.
type TaskClass string

const (
	ClassQuestion  TaskClass = "question"
	ClassSmallEdit TaskClass = "small-edit"
	ClassDebug     TaskClass = "debug"
	ClassMultiFile TaskClass = "multi-file"
)

// Config controls the System-1 (local $0) -> cheap-api -> frontier escalation chain.
type Config struct {
	LocalBackend    string // default "native"
	LocalModel      string // default "local/myharness-sys1"
	LocalBaseURL    string // optional HARNESS_LOCAL_BASE_URL / MYHARNESS_SYS1_BASE_URL override
	CheapBackend    string // optional middle tier (defaults to EscalateBackend)
	CheapModel      string // optional cheap-api model (default "gpt-5-mini")
	EscalateBackend string // default "codex"
	EscalateModel   string // optional model override for System 2 frontier
	VerifyCmd       string // optional shell command run in worktree to verify System 1 (e.g. "go test ./...")
	MaxLocalSteps   int    // optional step cap for System 1 before escalating
	UseSys1Router    bool // feature flag: classify task via local/myharness-sys1 Task Router
	UseACON          bool // feature flag: compress bulky (>4KB) observations via local/myharness-sys1 before cloud handoff
	CheckLocalHealth  bool // pre-flight /health check to skip wasted local worktree when llama-server is offline
	Sys1Client        *sys1.Client
	DecisionClient    *DecisionClient // optional non-autoregressive System-1 Decision Router (Laya / Rust-Laya / open-jev)
	DecisionRouterURL string          // optional MYHARNESS_ROUTER_URL override (default http://127.0.0.1:8081)
	Permissions       adapter.PermissionProfile
	Budget           cost.Budget
	Images           []string
	NoWorktree       bool
	ResumeHandle     string // optional backend session handle to resume conversation natively
	ResumeBackend    string // backend that owns ResumeHandle (e.g. "codex", "claude")
	AlwaysTryLocal   bool   // if true, even multi-file tasks try System 1 first
}

// RouteResult records the full outcome across System 1 and (if triggered) System 2.
type RouteResult struct {
	Class          TaskClass         `json:"class"`
	Tier           sys1.Tier         `json:"tier,omitempty"`
	RouterModel    string            `json:"router_model,omitempty"` // e.g. "laya", "sys1-1.7b", "heuristic"
	ReadOnly       bool              `json:"read_only,omitempty"`
	Effort         string            `json:"effort,omitempty"` // low | medium | high
	RouterReason   string            `json:"router_reason,omitempty"`
	ACONCompressed bool              `json:"acon_compressed,omitempty"`
	Escalated      bool              `json:"escalated"`
	EscalateWhy    string            `json:"escalate_why,omitempty"`
	LocalRun       *store.RunSummary `json:"local_run,omitempty"`
	FinalRun       *store.RunSummary `json:"final_run"`
	TotalCostUSD   float64           `json:"total_cost_usd"`
}

// Classify uses fast zero-token heuristics to bucket a prompt before spending any API call.
func Classify(prompt string) TaskClass {
	p := strings.ToLower(strings.TrimSpace(prompt))

	// Short greetings / conversational prompts are lightweight read-only questions, never code edits.
	if len(p) <= 24 {
		for _, g := range []string{"hi", "hello", "hey", "yo", "sup", "thanks", "thank you", "ping", "test"} {
			if p == g || strings.HasPrefix(p, g+" ") || strings.HasPrefix(p, g+"!") {
				return ClassQuestion
			}
		}
	}

	for _, kw := range []string{"refactor", "migrate", "redesign", "across all", "multi-file", "entire repo", "architecture"} {
		if strings.Contains(p, kw) {
			return ClassMultiFile
		}
	}
	for _, kw := range []string{"explain", "summarize", "what does", "how does", "where is", "list all", "describe", "which file", "what is"} {
		if strings.HasPrefix(p, kw) || strings.Contains(p, " "+kw+" ") {
			return ClassQuestion
		}
	}
	for _, kw := range []string{"bug", "fix", "panic", "error", "failing", "crash", "race", "broken", "debug"} {
		if strings.Contains(p, kw) {
			return ClassDebug
		}
	}
	if len(p) > 360 {
		return ClassMultiFile
	}
	return ClassSmallEdit
}

// Run executes the System-1 -> cheap-api -> frontier cost-optimised routing flow.
func Run(ctx context.Context, eng *daemon.Engine, prompt string, cfg Config) (*RouteResult, error) {
	if cfg.LocalBackend == "" {
		cfg.LocalBackend = "native"
	}
	if cfg.LocalModel == "" {
		cfg.LocalModel = sys1.PresetModel
	}
	if cfg.EscalateBackend == "" {
		cfg.EscalateBackend = "codex"
	}
	if cfg.CheapBackend == "" {
		cfg.CheapBackend = cfg.EscalateBackend
	}
	if cfg.CheapModel == "" {
		cfg.CheapModel = "gpt-5-mini"
	}
	if cfg.Permissions == "" {
		cfg.Permissions = adapter.PermEditWorkspace
	}

	s1Client := cfg.Sys1Client
	if s1Client == nil && (cfg.UseSys1Router || cfg.UseACON) {
		s1Client = sys1.NewClient(cfg.LocalBaseURL)
	}

	class := Classify(prompt)
	res := &RouteResult{Class: class, Tier: sys1.TierLocal, RouterModel: "heuristic"}
	if class == ClassMultiFile {
		res.Tier = sys1.TierFrontier
		res.Effort = "high"
	} else if class == ClassQuestion {
		res.ReadOnly = true
		res.Effort = "low"
	}

	// 1. Primary Model Router: non-autoregressive System-1 Decision Model (Laya / Rust-Laya / open-jev).
	decClient := cfg.DecisionClient
	if decClient == nil && cfg.DecisionRouterURL != "" {
		decClient = NewDecisionClient(cfg.DecisionRouterURL)
	} else if decClient == nil && cfg.CheckLocalHealth {
		decClient = NewDecisionClient("")
	}
	modelRouted := false
	if decClient != nil {
		if dec, err := decClient.Route(ctx, prompt, len(cfg.Images) > 0); err == nil {
			res.Tier = dec.Tier
			res.ReadOnly = dec.ReadOnly
			res.Effort = dec.Effort
			res.RouterModel = dec.Model
			if res.RouterModel == "" {
				res.RouterModel = "laya"
			}
			res.RouterReason = dec.Reason
			modelRouted = true
		}
	}

	// 2. Secondary Model Router: generative MyHarness-Sys1-1.7B-GRPO Task Router (if Laya not running).
	if !modelRouted && cfg.UseSys1Router && s1Client != nil {
		if dec, err := s1Client.ClassifyTask(ctx, prompt); err == nil {
			res.Tier = dec.Tier
			res.RouterModel = "sys1-1.7b"
			res.RouterReason = dec.Reason
		}
	}

	// Apply read-only tightening when the decision model classifies this as a pure query/review.
	effectivePerm := cfg.Permissions
	if res.ReadOnly && effectivePerm != adapter.PermReadOnly {
		effectivePerm = adapter.PermReadOnly
	}

	// Skip System 1 only when routed directly to cheap-api or frontier (unless AlwaysTryLocal is set).
	tryLocal := cfg.AlwaysTryLocal || res.Tier == sys1.TierLocal
	// Fast pre-flight check (150ms): if using the real local Sys1 server and it is offline,
	// skip creating a wasted local worktree and escalate immediately.
	if tryLocal && cfg.CheckLocalHealth && cfg.LocalBackend == "native" && sys1.IsPreset(cfg.LocalModel) {
		if !isLocalEndpointUp(sys1.ResolveBaseURL(cfg.LocalBaseURL)) {
			tryLocal = false
			res.Escalated = true
			res.EscalateWhy = "local Sys1 server offline (:8080) — start with ./scripts/serve-sys1.sh for $0 local"
		}
	}
	// Read-only questions don't need git worktree isolation (faster, no leftover branches).
	noWorktree := cfg.NoWorktree || class == ClassQuestion || cfg.Permissions == adapter.PermReadOnly
	var rawFailureDetail string

	if tryLocal {
		env := make(map[string]string)
		if cfg.LocalBaseURL != "" {
			env["HARNESS_LOCAL_BASE_URL"] = cfg.LocalBaseURL
		}
		if cfg.MaxLocalSteps > 0 {
			env["HARNESS_MAX_STEPS"] = strconv.Itoa(cfg.MaxLocalSteps)
		}
		localRun, err := eng.StartRun(ctx, daemon.StartRunRequest{
			Backend:     cfg.LocalBackend,
			Model:       cfg.LocalModel,
			Prompt:      prompt,
			Permissions: cfg.Permissions,
			Budget:      cfg.Budget,
			Images:      cfg.Images,
			NoWorktree:  noWorktree,
			Env:         env,
		}, true)
		if err == nil && localRun != nil {
			res.LocalRun = localRun
			res.TotalCostUSD += localRun.CostUSD

			if localRun.Status == "completed" {
				if cfg.VerifyCmd != "" {
					verifyOut, verifyErr := runVerify(ctx, localRun.Workdir, cfg.VerifyCmd)
					if verifyErr == nil {
						res.FinalRun = localRun
						return res, nil
					}
					res.Escalated = true
					rawFailureDetail = verifyOut
					res.EscalateWhy = fmt.Sprintf("local verification failed (%s): %s", cfg.VerifyCmd, trimStr(verifyOut, 400))
				} else if !res.ReadOnly && effectivePerm != adapter.PermReadOnly {
					// Auto-verify edits against declarative harness.pipeline.yaml if present (OpenAI Harness Eng. pattern).
					if pl, _, perr := pipeline.Discover(localRun.Workdir); perr == nil && pl != nil {
						if pres, rerr := pipeline.Run(ctx, localRun.Workdir, pl); rerr == nil && pres != nil && !pres.Passed {
							res.Escalated = true
							rawFailureDetail = pres.FailureSummary()
							res.EscalateWhy = fmt.Sprintf("pipeline %q failed: %s", pl.Name, trimStr(rawFailureDetail, 360))
						} else {
							res.FinalRun = localRun
							return res, nil
						}
					} else {
						res.FinalRun = localRun
						return res, nil
					}
				} else {
					res.FinalRun = localRun
					return res, nil
				}
			} else {
				res.Escalated = true
				rawFailureDetail = localRun.ErrorMsg
				res.EscalateWhy = fmt.Sprintf("local run ended with status=%s (%s)", localRun.Status, trimStr(localRun.ErrorMsg, 240))
			}
		} else {
			res.Escalated = true
			if err != nil {
				res.EscalateWhy = fmt.Sprintf("local backend unavailable: %v", err)
			} else {
				res.EscalateWhy = "local run returned nil summary"
			}
		}
	} else if !res.Escalated {
		res.Escalated = true
		if res.RouterReason != "" {
			res.EscalateWhy = fmt.Sprintf("sys1 router chose %s (%s)", res.Tier, res.RouterReason)
		} else {
			res.EscalateWhy = fmt.Sprintf("classified as %s; routed directly to %s", class, res.Tier)
		}
	}

	// Optional ACON Observation Compressor pre-hook: compress bulky (>4KB or spilled) failure output
	// locally via MyHarness-Sys1-1.7B-GRPO before paying cloud tokens for it.
	handoffReason := res.EscalateWhy
	if cfg.UseACON && s1Client != nil && shouldCompressACON(rawFailureDetail) {
		if compressed, err := s1Client.CompressObservation(ctx, rawFailureDetail); err == nil && compressed != "" {
			res.ACONCompressed = true
			handoffReason = "[ACON compressed failure]\n" + compressed
		}
	}

	// Build a compact structured handoff (never raw transcripts!) for System 2.
	handoffPrompt := buildHandoffPrompt(ctx, eng.Store, prompt, res.LocalRun, handoffReason)
	parentID := ""
	if res.LocalRun != nil {
		parentID = res.LocalRun.RunID
	}

	remainingBudget := cfg.Budget
	if remainingBudget.MaxUSD > 0 && res.TotalCostUSD > 0 {
		rem := remainingBudget.MaxUSD - res.TotalCostUSD
		if rem < 0.01 {
			rem = 0.01
		}
		remainingBudget.MaxUSD = rem
	}

	// When local Sys1 is offline on a read-only query or small edit, step to the 8x cheaper
	// middle tier (e.g. gpt-5-mini) instead of jumping straight to expensive frontier models.
	if res.Tier == sys1.TierLocal && res.LocalRun == nil && (res.ReadOnly || class == ClassQuestion || class == ClassSmallEdit) && cfg.CheapModel != "" {
		res.Tier = sys1.TierCheapAPI
	}

	targetBackend := cfg.EscalateBackend
	targetModel := cfg.EscalateModel
	if res.Tier == sys1.TierCheapAPI {
		targetBackend = cfg.CheapBackend
		targetModel = cfg.CheapModel
		// Codex CLI with ChatGPT OAuth (no OPENAI_API_KEY) does not expose gpt-5-mini;
		// use Codex's default ChatGPT-eligible model with low reasoning effort instead.
		if targetBackend == "codex" && targetModel == "gpt-5-mini" && os.Getenv("OPENAI_API_KEY") == "" {
			targetModel = ""
			if res.Effort == "" {
				res.Effort = "low"
			}
		}
	}

	resumeHandle := ""
	if cfg.ResumeHandle != "" && (cfg.ResumeBackend == "" || cfg.ResumeBackend == targetBackend) {
		resumeHandle = cfg.ResumeHandle
		// When natively resuming an active thread (e.g. codex exec resume), send the direct
		// follow-up prompt instead of wrapping it as a cold handoff.
		if res.LocalRun == nil {
			handoffPrompt = prompt
		}
	}

	finalRun, err := eng.StartRun(ctx, daemon.StartRunRequest{
		ParentRunID:     parentID,
		Backend:         targetBackend,
		Model:           targetModel,
		Prompt:          handoffPrompt,
		Permissions:     effectivePerm,
		Budget:          remainingBudget,
		Images:          cfg.Images,
		NoWorktree:      noWorktree,
		ResumeHandle:    resumeHandle,
		ReasoningEffort: res.Effort,
	}, true)
	if err != nil {
		return res, err
	}
	res.FinalRun = finalRun
	res.TotalCostUSD += finalRun.CostUSD
	return res, nil
}

func isLocalEndpointUp(baseURL string) bool {
	healthURL := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1") + "/health"
	client := &http.Client{Timeout: 180 * time.Millisecond}
	resp, err := client.Get(healthURL)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == 200
}

func shouldCompressACON(output string) bool {
	return len(output) > sys1.ACONThresholdBytes || strings.Contains(output, ".harness/blobs/")
}

func buildHandoffPrompt(ctx context.Context, st *store.Store, originalPrompt string, localRun *store.RunSummary, reason string) string {
	if localRun == nil {
		return originalPrompt
	}
	files, _ := st.ListFilesTouched(ctx, localRun.RunID)
	var b strings.Builder
	b.WriteString(originalPrompt)
	b.WriteString("\n\n---\n[MyHarness System-1 -> System-2 Handoff]\n")
	fmt.Fprintf(&b, "Prior local attempt (%s / %s) escalated because: %s\n", localRun.Model, localRun.RunID, reason)
	if len(files) > 0 {
		fmt.Fprintf(&b, "Files touched during local attempt: %s\n", strings.Join(files, ", "))
	}
	b.WriteString("Start from a clean worktree and complete the task cleanly.")
	return b.String()
}

func runVerify(ctx context.Context, workdir, verifyCmd string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(vctx, "/bin/sh", "-c", verifyCmd)
	cmd.Dir = workdir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

func trimStr(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen && maxLen > 3 {
		return s[:maxLen-3] + "..."
	}
	return s
}
