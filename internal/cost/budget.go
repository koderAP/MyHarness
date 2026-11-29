package cost

import (
	"fmt"
	"sync"
)

// Budget defines hard spend and token limits for a single run.
type Budget struct {
	MaxUSD    float64 `json:"max_usd,omitempty"`
	MaxTokens int64   `json:"max_tokens,omitempty"`
	WallMs    int64   `json:"wall_ms,omitempty"`
}

// BudgetSnapshot captures cumulative usage for a live run.
type BudgetSnapshot struct {
	CostUSD           float64
	CacheSavingsUSD   float64
	InputTokens       int64
	CachedInputTokens int64
	OutputTokens      int64
	ReasoningTokens   int64
}

// TotalTokens returns input + output tokens.
func (s BudgetSnapshot) TotalTokens() int64 {
	return s.InputTokens + s.OutputTokens
}

// BudgetEnforcer tracks live spend and signals when a run exceeds its budget.
type BudgetEnforcer struct {
	mu     sync.Mutex
	limit  Budget
	totals BudgetSnapshot
}

// NewBudgetEnforcer creates a live budget guard for a run.
func NewBudgetEnforcer(limit Budget) *BudgetEnforcer {
	return &BudgetEnforcer{limit: limit}
}

// Record adds a turn's token and USD usage and checks whether any hard cap was breached.
func (b *BudgetEnforcer) Record(input, cachedInput, output, reasoning int64, costUSD, savingsUSD float64) (exceeded bool, reason string, snap BudgetSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.totals.InputTokens += input
	b.totals.CachedInputTokens += cachedInput
	b.totals.OutputTokens += output
	b.totals.ReasoningTokens += reasoning
	b.totals.CostUSD += costUSD
	b.totals.CacheSavingsUSD += savingsUSD
	snap = b.totals

	if b.limit.MaxUSD > 0 && b.totals.CostUSD >= b.limit.MaxUSD {
		return true, fmt.Sprintf("USD budget exceeded: $%.4f >= $%.4f", b.totals.CostUSD, b.limit.MaxUSD), snap
	}
	if b.limit.MaxTokens > 0 && b.totals.TotalTokens() >= b.limit.MaxTokens {
		return true, fmt.Sprintf("token budget exceeded: %d >= %d", b.totals.TotalTokens(), b.limit.MaxTokens), snap
	}
	return false, "", snap
}

// Snapshot returns the current cumulative totals.
func (b *BudgetEnforcer) Snapshot() BudgetSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totals
}
