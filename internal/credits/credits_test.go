package credits

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAllowancePersistenceAndRemainingDisplay(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "credits.json")
	if err := SetAllowance(cfgPath, "claude", 25.0); err != nil {
		t.Fatalf("SetAllowance failed: %v", err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.Allowances["claude"] != 25.0 {
		t.Fatalf("got allowance %v, want 25.0", cfg.Allowances["claude"])
	}

	p := ProviderStatus{
		ID:           "claude",
		SpentUSD:     3.50,
		AllowanceUSD: 25.0,
		HasAllowance: true,
	}
	if got := p.RemainingDisplay(); got != "$21.50 / $25.00" {
		t.Fatalf("RemainingDisplay = %q, want $21.50 / $25.00", got)
	}

	if err := ClearAllowance(cfgPath, "claude"); err != nil {
		t.Fatalf("ClearAllowance failed: %v", err)
	}
	cfg2, _ := LoadConfig(cfgPath)
	if _, exists := cfg2.Allowances["claude"]; exists {
		t.Fatalf("expected claude allowance to be cleared")
	}
}

func TestCheckAllWithMockOpenRouterLiveBalance(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key")
	cfgPath := filepath.Join(t.TempDir(), "credits.json")
	_ = SetAllowance(cfgPath, "codex", 20.0)

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.String(), "/auth/key") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"data":{"limit":50.0,"limit_remaining":42.75,"usage":7.25}}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
			}, nil
		}),
	}

	rows := CheckAll(context.Background(), "", CheckOptions{
		ConfigPath:    cfgPath,
		HTTPClient:    client,
		OpenRouterURL: "http://mock-openrouter.local/api/v1/auth/key",
		Sys1BaseURL:   "http://mock-sys1.local/v1",
	})

	var foundOR, foundCodex bool
	for _, r := range rows {
		if r.ID == "openrouter" {
			foundOR = true
			if r.LiveRemaining == nil || *r.LiveRemaining != 42.75 {
				t.Fatalf("unexpected OpenRouter live balance: %+v", r)
			}
			if r.RemainingDisplay() != "$42.75 (live API)" {
				t.Fatalf("unexpected display: %q", r.RemainingDisplay())
			}
		}
		if r.ID == "codex" {
			foundCodex = true
			if !r.HasAllowance || r.AllowanceUSD != 20.0 {
				t.Fatalf("expected codex allowance 20.0, got %+v", r)
			}
		}
	}
	if !foundOR || !foundCodex {
		t.Fatalf("missing expected providers (openrouter=%v, codex=%v)", foundOR, foundCodex)
	}
}
