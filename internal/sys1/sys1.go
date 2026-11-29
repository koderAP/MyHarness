package sys1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// PresetModel is the canonical model ID for MyHarness-Sys1-1.7B-GRPO ($0 local).
	PresetModel = "local/myharness-sys1"

	// WireModel is the model name sent to llama-server / Ollama.
	WireModel = "myharness-sys1"

	// DefaultBaseURL is the default llama-server OpenAI-compatible endpoint.
	DefaultBaseURL = "http://127.0.0.1:8080/v1"

	// DefaultToolMaxTokens gives enough room for both concise tool calls and full submit(summary) JSON without mid-JSON truncation.
	DefaultToolMaxTokens = 384

	// ACONThresholdBytes triggers ACON observation compression before cloud handoff.
	ACONThresholdBytes = 4096

	// ACISystemPrompt is the exact 5-tool ACI system prompt MyHarness-Sys1-1.7B-GRPO was trained on.
	ACISystemPrompt = `You are MyHarness System-1, a fast, minimal coding-agent executor. Emit direct tool calls with ZERO verbose commentary or thinking tags. Use ONLY the provided tools (view, search, edit, run, submit). Rules: (1) view at most 120 lines; (2) edit old_text must be an exact unique substring of the file and produce valid syntax; (3) never repeat a failed tool call unchanged — read the error and fix it in 1 step; (4) [observation masked: ...] marks prior truncated tool output.`

	// RouterSystemPrompt is the exact Task Router prompt MyHarness-Sys1-1.7B-GRPO was trained on.
	RouterSystemPrompt = `You are the MyHarness Task Router. Classify the incoming engineering task into one of three tiers: local ($0: single-file edit, repo Q&A, localization, running tests, simple bug fix), cheap-api (moderate 2-4 file feature/test change), or frontier (complex multi-file architecture, concurrency/distributed debugging, security audit). Output ONLY a single JSON object: {"tier": "local"|"cheap-api"|"frontier", "reason": "<short reason>"}.`

	// ACONSystemPrompt is the exact ACON Observation Compressor prompt MyHarness-Sys1-1.7B-GRPO was trained on.
	ACONSystemPrompt = `You are the MyHarness ACON Observation Compressor. Compress the raw tool output into <=120 tokens containing ONLY: (1) failing test/command names, (2) exact file:line locations, (3) root error message, and (4) key symbol names. Drop all passing tests, build boilerplate, and timestamps.`
)

// IsPreset returns true when model refers to the MyHarness-Sys1-1.7B-GRPO preset.
func IsPreset(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == PresetModel || m == "myharness-sys1" || m == "ollama/myharness-sys1" || strings.HasPrefix(m, "local/myharness-sys1")
}

// ResolveBaseURL returns the configured System-1 base URL, honoring MYHARNESS_SYS1_BASE_URL.
func ResolveBaseURL(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimRight(strings.TrimSpace(override), "/")
	}
	if v := strings.TrimSpace(os.Getenv("MYHARNESS_SYS1_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultBaseURL
}

// Tier is a routing tier predicted by the System-1 Task Router.
type Tier string

const (
	TierLocal    Tier = "local"
	TierCheapAPI Tier = "cheap-api"
	TierFrontier Tier = "frontier"
)

// RouteDecision is the structured JSON output of the System-1 Task Router.
type RouteDecision struct {
	Tier   Tier   `json:"tier"`
	Reason string `json:"reason"`
}

// Client calls MyHarness-Sys1-1.7B-GRPO for lightweight System-1 pre-hooks (routing & ACON compression).
type Client struct {
	BaseURL    string
	Model      string
	HTTPClient *http.Client
}

// NewClient constructs a System-1 pre-hook client.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL: ResolveBaseURL(baseURL),
		Model:   WireModel,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

type simpleChatReq struct {
	Model       string          `json:"model"`
	Messages    []simpleMessage `json:"messages"`
	Temperature float64         `json:"temperature"`
	MaxTokens   int             `json:"max_tokens"`
}

type simpleMessage struct {
	Role             string `json:"role"`
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type simpleChatResp struct {
	Choices []struct {
		Message simpleMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// ClassifyTask asks MyHarness-Sys1-1.7B-GRPO to classify a task into local | cheap-api | frontier.
func (c *Client) ClassifyTask(ctx context.Context, taskPrompt string) (RouteDecision, error) {
	raw, err := c.complete(ctx, RouterSystemPrompt, taskPrompt, 64)
	if err != nil {
		return RouteDecision{}, err
	}
	return ParseRouteDecision(raw)
}

// ParseRouteDecision extracts {"tier": ..., "reason": ...} from model output.
func ParseRouteDecision(raw string) (RouteDecision, error) {
	s := strings.TrimSpace(raw)
	// Strip optional markdown code fences if present.
	if strings.HasPrefix(s, "```") {
		lines := strings.Split(s, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
			if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
				lines = lines[:len(lines)-1]
			}
			s = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	// Extract first JSON object substring if any stray text surrounds it.
	if start := strings.IndexByte(s, '{'); start >= 0 {
		if end := strings.LastIndexByte(s, '}'); end > start {
			s = s[start : end+1]
		}
	}

	var dec RouteDecision
	if err := json.Unmarshal([]byte(s), &dec); err != nil {
		return RouteDecision{}, fmt.Errorf("parse sys1 route JSON %q: %w", raw, err)
	}
	switch dec.Tier {
	case TierLocal, TierCheapAPI, TierFrontier:
		return dec, nil
	default:
		return RouteDecision{}, fmt.Errorf("invalid sys1 route tier %q", dec.Tier)
	}
}

// CompressObservation compresses bulky tool output (>4KB or spilled) into <=120 tokens
// using MyHarness-Sys1-1.7B-GRPO before handing off to a paid cloud model.
func (c *Client) CompressObservation(ctx context.Context, rawOutput string) (string, error) {
	if strings.TrimSpace(rawOutput) == "" {
		return "", nil
	}
	// Keep input within the 8K KV window (~24KB max chars) by taking head + tail if gigantic.
	input := rawOutput
	if len(input) > 20000 {
		input = input[:6000] + "\n... [middle truncated] ...\n" + input[len(input)-12000:]
	}
	out, err := c.complete(ctx, ACONSystemPrompt, input, 150)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (c *Client) complete(ctx context.Context, sysPrompt, userContent string, maxTokens int) (string, error) {
	body, err := json.Marshal(simpleChatReq{
		Model: c.Model,
		Messages: []simpleMessage{
			{Role: "system", Content: sysPrompt},
			{Role: "user", Content: userContent},
		},
		Temperature: 0.0,
		MaxTokens:   maxTokens,
	})
	if err != nil {
		return "", err
	}

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("sys1 POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("sys1 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed simpleChatResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode sys1 response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", fmt.Errorf("sys1 error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("sys1 returned no choices")
	}
	msg := parsed.Choices[0].Message
	if strings.TrimSpace(msg.Content) != "" {
		return msg.Content, nil
	}
	return msg.ReasoningContent, nil
}
