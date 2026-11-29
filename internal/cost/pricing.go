package cost

import (
	"encoding/json"
	"os"
	"strings"
)

// ModelRate defines USD cost per 1,000,000 tokens.
type ModelRate struct {
	InputPer1M       float64 `json:"input_per_1m"`
	CachedInputPer1M float64 `json:"cached_input_per_1m"`
	OutputPer1M      float64 `json:"output_per_1m"`
	// ReasoningPer1M defaults to OutputPer1M when zero (matches OpenAI/Anthropic billing).
	ReasoningPer1M float64 `json:"reasoning_per_1m,omitempty"`
}

// PriceResult is the itemized USD breakdown for a model turn.
type PriceResult struct {
	CostUSD         float64
	CacheSavingsUSD float64
	CacheHitRate    float64
	Estimated       bool // true if model wasn't in table and fell back to default rate
}

// PriceTable holds versioned per-model token rates.
type PriceTable struct {
	Version string               `json:"version"`
	Rates   map[string]ModelRate `json:"rates"`
}

// DefaultPriceTable returns a baseline pricing table (USD per 1M tokens).
// Users can override or extend this via `.harness/pricing.json`.
func DefaultPriceTable() *PriceTable {
	return &PriceTable{
		Version: "2026-11-29",
		Rates: map[string]ModelRate{
			// OpenAI / Codex models
			"gpt-5.3-codex":    {InputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
			"gpt-5.2-codex":    {InputPer1M: 1.75, CachedInputPer1M: 0.175, OutputPer1M: 10.00},
			"gpt-5.4":          {InputPer1M: 2.50, CachedInputPer1M: 0.25, OutputPer1M: 15.00},
			"gpt-5":            {InputPer1M: 1.25, CachedInputPer1M: 0.125, OutputPer1M: 10.00},
			"gpt-5-mini":       {InputPer1M: 0.25, CachedInputPer1M: 0.025, OutputPer1M: 2.00},
			"codex-mini-latest": {InputPer1M: 1.50, CachedInputPer1M: 0.375, OutputPer1M: 6.00},
			"o3":               {InputPer1M: 2.00, CachedInputPer1M: 0.50, OutputPer1M: 8.00},
			"o4-mini":          {InputPer1M: 1.10, CachedInputPer1M: 0.275, OutputPer1M: 4.40},

			// Anthropic / Claude models
			"claude-opus-4-6":   {InputPer1M: 15.00, CachedInputPer1M: 1.50, OutputPer1M: 75.00},
			"claude-sonnet-4-6": {InputPer1M: 3.00, CachedInputPer1M: 0.30, OutputPer1M: 15.00},
			"claude-haiku-4-5":  {InputPer1M: 0.80, CachedInputPer1M: 0.08, OutputPer1M: 4.00},

			// Google / Gemini models
			"gemini-2.5-pro":   {InputPer1M: 1.25, CachedInputPer1M: 0.31, OutputPer1M: 10.00},
			"gemini-2.5-flash": {InputPer1M: 0.15, CachedInputPer1M: 0.0375, OutputPer1M: 0.60},
		},
	}
}

// LoadPriceTable merges an optional JSON override file on top of DefaultPriceTable.
func LoadPriceTable(overridePath string) *PriceTable {
	pt := DefaultPriceTable()
	if overridePath == "" {
		return pt
	}
	data, err := os.ReadFile(overridePath)
	if err != nil {
		return pt
	}
	var custom PriceTable
	if err := json.Unmarshal(data, &custom); err != nil {
		return pt
	}
	if custom.Version != "" {
		pt.Version = custom.Version
	}
	for k, v := range custom.Rates {
		pt.Rates[strings.ToLower(k)] = v
	}
	return pt
}

// Lookup resolves a model name to its ModelRate.
// Local models (ollama/, local/, mlx/, llama/) always return zero cost.
func (pt *PriceTable) Lookup(model string) (ModelRate, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ModelRate{}, false
	}
	for _, prefix := range []string{"ollama/", "local/", "mlx/", "llama/"} {
		if strings.HasPrefix(m, prefix) {
			return ModelRate{}, true
		}
	}
	if r, ok := pt.Rates[m]; ok {
		return r, true
	}
	// Prefix match for dated snapshots (e.g. gpt-5.3-codex-2026-08-01).
	bestLen := 0
	var bestRate ModelRate
	for k, r := range pt.Rates {
		if strings.HasPrefix(m, k) && len(k) > bestLen {
			bestLen = len(k)
			bestRate = r
		}
	}
	if bestLen > 0 {
		return bestRate, true
	}
	return ModelRate{}, false
}

// Price calculates the USD cost and cache savings for a single turn's token counts.
// Note: Codex reports `input_tokens` as total input tokens (including `cached_input_tokens`).
func (pt *PriceTable) Price(model string, inputTokens, cachedInputTokens, outputTokens, reasoningTokens int64) PriceResult {
	rate, found := pt.Lookup(model)
	estimated := false
	if !found {
		// Conservative fallback rate if model is unknown so budget caps still protect spend.
		rate = ModelRate{InputPer1M: 2.00, CachedInputPer1M: 0.25, OutputPer1M: 10.00}
		estimated = true
	}

	if cachedInputTokens > inputTokens {
		cachedInputTokens = inputTokens
	}
	uncachedInput := inputTokens - cachedInputTokens

	reasoningRate := rate.ReasoningPer1M
	if reasoningRate == 0 {
		reasoningRate = rate.OutputPer1M
	}

	const perMillion = 1_000_000.0
	uncachedCost := float64(uncachedInput) * rate.InputPer1M / perMillion
	cachedCost := float64(cachedInputTokens) * rate.CachedInputPer1M / perMillion
	outputCost := float64(outputTokens) * rate.OutputPer1M / perMillion
	// OpenAI/Codex `output_tokens` typically includes `reasoning_output_tokens`;
	// only add separate reasoning surcharge when a distinct ReasoningPer1M is configured.
	reasoningExtra := 0.0
	if rate.ReasoningPer1M > 0 && reasoningTokens > 0 {
		reasoningExtra = float64(reasoningTokens) * (reasoningRate - rate.OutputPer1M) / perMillion
	}

	totalCost := uncachedCost + cachedCost + outputCost + reasoningExtra
	cacheSavings := float64(cachedInputTokens) * (rate.InputPer1M - rate.CachedInputPer1M) / perMillion
	if cacheSavings < 0 {
		cacheSavings = 0
	}

	hitRate := 0.0
	if inputTokens > 0 {
		hitRate = float64(cachedInputTokens) / float64(inputTokens)
	}

	return PriceResult{
		CostUSD:         totalCost,
		CacheSavingsUSD: cacheSavings,
		CacheHitRate:    hitRate,
		Estimated:       estimated,
	}
}
