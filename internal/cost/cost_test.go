package cost

import (
	"math"
	"testing"
)

func TestPriceCalculationAndCacheSavings(t *testing.T) {
	pt := DefaultPriceTable()

	// gpt-5.3-codex: $2.00/1M input, $0.20/1M cached, $12.00/1M output
	// 100k input (80k cached, 20k uncached), 10k output:
	// uncached = 0.02 * 2.00 = $0.04
	// cached   = 0.08 * 0.20 = $0.016
	// output   = 0.01 * 12.00 = $0.12
	// total    = $0.176
	// savings  = 0.08 * (2.00 - 0.20) = $0.144
	res := pt.Price("gpt-5.3-codex", 100_000, 80_000, 10_000, 2_000)
	if res.Estimated {
		t.Fatalf("expected known model, got Estimated=true")
	}
	if math.Abs(res.CostUSD-0.176) > 1e-9 {
		t.Fatalf("CostUSD = %.6f, want 0.176", res.CostUSD)
	}
	if math.Abs(res.CacheSavingsUSD-0.144) > 1e-9 {
		t.Fatalf("CacheSavingsUSD = %.6f, want 0.144", res.CacheSavingsUSD)
	}
	if math.Abs(res.CacheHitRate-0.80) > 1e-9 {
		t.Fatalf("CacheHitRate = %.4f, want 0.80", res.CacheHitRate)
	}

	// Local model must be $0.
	local := pt.Price("ollama/qwen3-coder-next", 50_000, 0, 5_000, 0)
	if local.CostUSD != 0 || local.Estimated {
		t.Fatalf("expected local model $0 and non-estimated, got %+v", local)
	}
}

func TestBudgetEnforcer(t *testing.T) {
	be := NewBudgetEnforcer(Budget{MaxUSD: 0.10, MaxTokens: 50_000})

	exceeded, _, _ := be.Record(10_000, 5_000, 1_000, 0, 0.04, 0.01)
	if exceeded {
		t.Fatalf("unexpected breach at $0.04")
	}

	exceeded, reason, snap := be.Record(15_000, 10_000, 2_000, 0, 0.07, 0.02)
	if !exceeded {
		t.Fatalf("expected USD budget breach at $0.11")
	}
	if reason == "" || snap.CostUSD < 0.10 {
		t.Fatalf("unexpected reason=%q snap=%+v", reason, snap)
	}
}
