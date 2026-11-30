package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/myharness/harness/internal/sys1"
)

const DefaultDecisionRouterURL = "http://127.0.0.1:8081"

// DecisionResult is the typed output of a non-autoregressive System-1 Decision Model
// (such as Laya / open-jev / hosted Jev) returned in a single forward pass.
type DecisionResult struct {
	Tier       sys1.Tier `json:"tier"`       // local | cheap-api | frontier
	ReadOnly   bool      `json:"read_only"`  // true for Q&A / review / explanation (skip heavy shell/edit loops)
	Effort     string    `json:"effort"`     // low | medium | high
	Confidence float64   `json:"confidence"` // calibrated probability [0..1]
	Model      string    `json:"model"`      // e.g. "laya", "open-jev"
	LatencyMs  float64   `json:"latency_ms"`
	Reason     string    `json:"reason"`
}

// DecisionClient calls a model-agnostic System-1 Decision Router endpoint (POST /route).
// Compatible with scripts/serve-laya.py (Laya ModernBERT-large) or custom open-jev / Jev adapters.
type DecisionClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// ResolveDecisionRouterURL returns MYHARNESS_ROUTER_URL or the default local Laya port (:8081).
func ResolveDecisionRouterURL(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimRight(strings.TrimSpace(override), "/")
	}
	if v := strings.TrimSpace(os.Getenv("MYHARNESS_ROUTER_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultDecisionRouterURL
}

// NewDecisionClient constructs a fast HTTP client for the System-1 Decision Router.
func NewDecisionClient(baseURL string) *DecisionClient {
	return &DecisionClient{
		BaseURL: ResolveDecisionRouterURL(baseURL),
		HTTPClient: &http.Client{
			Timeout: 3 * time.Second,
		},
	}
}

// Route sends the prompt to the non-autoregressive System-1 Decision Model and returns
// calibrated routing decisions (tier, read_only, reasoning effort).
func (c *DecisionClient) Route(ctx context.Context, prompt string, hasAttachments bool) (DecisionResult, error) {
	if c == nil || c.BaseURL == "" {
		return DecisionResult{}, fmt.Errorf("decision router not configured")
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	body, err := json.Marshal(map[string]any{
		"prompt":          prompt,
		"has_attachments": hasAttachments,
	})
	if err != nil {
		return DecisionResult{}, err
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.BaseURL+"/route", bytes.NewReader(body))
	if err != nil {
		return DecisionResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return DecisionResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return DecisionResult{}, fmt.Errorf("decision router returned HTTP %d", resp.StatusCode)
	}

	var out DecisionResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return DecisionResult{}, err
	}
	switch out.Tier {
	case sys1.TierLocal, sys1.TierCheapAPI, sys1.TierFrontier:
	default:
		return DecisionResult{}, fmt.Errorf("invalid decision router tier %q", out.Tier)
	}
	switch strings.ToLower(out.Effort) {
	case "low", "medium", "high":
		out.Effort = strings.ToLower(out.Effort)
	default:
		if out.ReadOnly {
			out.Effort = "low"
		} else {
			out.Effort = "medium"
		}
	}
	return out, nil
}
