package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/store"
)

func TestWriteDiffComparisonPrintsBothRunMetricsAndFiles(t *testing.T) {
	var output bytes.Buffer
	runA := &store.RunSummary{
		RunID: "run-a", Backend: "codex", Model: "gpt-5.3-codex", Status: "completed",
		InputTokens: 1000, CachedInputTokens: 250, OutputTokens: 100, CostUSD: 0.0123, CacheSavingsUSD: 0.0045,
	}
	runB := &store.RunSummary{
		RunID: "run-b", Backend: "claude", Model: "claude-sonnet", Status: "failed",
		InputTokens: 2000, CachedInputTokens: 1000, OutputTokens: 300, CostUSD: 0.0456, CacheSavingsUSD: 0.0078,
	}

	if err := writeDiffComparison(&output, runA, []string{"a.go", "z.go"}, runB, nil); err != nil {
		t.Fatalf("writeDiffComparison: %v", err)
	}

	got := output.String()
	for _, want := range []string{
		"FIELD", "run-a", "run-b", "BACKEND", "codex", "claude", "MODEL", "gpt-5.3-codex", "claude-sonnet",
		"STATUS", "completed", "failed", "INPUT TOKENS", "1000", "2000", "CACHED TOKENS", "250", "1000",
		"OUTPUT TOKENS", "100", "300", "CACHE HIT", "25.0%", "50.0%", "COST USD", "$0.0123", "$0.0456",
		"CACHE SAVINGS USD", "$0.0045", "$0.0078", "FILES TOUCHED", "a.go, z.go", "-",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestCleanFormattingHelpers(t *testing.T) {
	if got := shortPath("/Users/me/MyHarness/.harness/worktrees/run-abc/internal/store/store.go", ""); got != "internal/store/store.go" {
		t.Fatalf("shortPath = %q, want internal/store/store.go", got)
	}
	if got := cleanShellCmd(`/bin/zsh -lc 'go test ./internal/store'`); got != "go test ./internal/store" {
		t.Fatalf("cleanShellCmd = %q, want go test ./internal/store", got)
	}
	if got := formatCompactTokens(1_015_686); got != "1.02M" {
		t.Fatalf("formatCompactTokens = %q, want 1.02M", got)
	}
}
