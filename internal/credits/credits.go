package credits

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/sys1"
)

// ProviderStatus summarizes auth/online status, tracked spend, and remaining credits for one backend.
type ProviderStatus struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Status       string  `json:"status"` // online | ready | key-set | offline | not-installed
	SpentUSD     float64 `json:"spent_usd"`
	SavedUSD     float64 `json:"saved_usd"`
	AllowanceUSD float64 `json:"allowance_usd,omitempty"`
	HasAllowance bool    `json:"has_allowance,omitempty"`
	LiveRemaining *float64 `json:"live_remaining_usd,omitempty"` // populated for providers with live balance APIs (e.g. OpenRouter)
	Unlimited    bool    `json:"unlimited,omitempty"`
	BillingURL   string  `json:"billing_url,omitempty"`
	Note         string  `json:"note,omitempty"`
}

// RemainingDisplay returns a concise human-readable remaining credits string.
func (p ProviderStatus) RemainingDisplay() string {
	if p.Unlimited {
		return "Unlimited ($0)"
	}
	if p.LiveRemaining != nil {
		return fmt.Sprintf("$%.2f (live API)", *p.LiveRemaining)
	}
	if p.HasAllowance {
		rem := p.AllowanceUSD - p.SpentUSD
		if rem < 0 {
			rem = 0
		}
		return fmt.Sprintf("$%.2f / $%.2f", rem, p.AllowanceUSD)
	}
	if p.Note != "" {
		return p.Note
	}
	return "—"
}

// Config holds persisted user-set credit allowances in ~/.harness/credits.json.
type Config struct {
	Allowances map[string]float64 `json:"allowances"`
}

// DefaultConfigPath returns ~/.harness/credits.json.
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".harness/credits.json"
	}
	return filepath.Join(home, ".harness", "credits.json")
}

// LoadConfig reads the persisted allowance config (returns empty map if missing).
func LoadConfig(path string) (Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	cfg := Config{Allowances: make(map[string]float64)}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{Allowances: make(map[string]float64)}, err
	}
	if cfg.Allowances == nil {
		cfg.Allowances = make(map[string]float64)
	}
	return cfg, nil
}

// SetAllowance saves a known credit balance or budget allowance for a provider.
func SetAllowance(path, provider string, usd float64) error {
	if path == "" {
		path = DefaultConfigPath()
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return fmt.Errorf("provider name is required")
	}
	if usd < 0 {
		return fmt.Errorf("allowance must be >= 0")
	}
	cfg, _ := LoadConfig(path)
	cfg.Allowances[provider] = usd
	return saveConfig(path, cfg)
}

// ClearAllowance removes a configured allowance for a provider.
func ClearAllowance(path, provider string) error {
	if path == "" {
		path = DefaultConfigPath()
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	cfg, _ := LoadConfig(path)
	delete(cfg.Allowances, provider)
	return saveConfig(path, cfg)
}

func saveConfig(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// CheckOptions allows overriding HTTP client and OpenRouter URL for testing.
type CheckOptions struct {
	ConfigPath    string
	HTTPClient    *http.Client
	OpenRouterURL string
	Sys1BaseURL   string
}

// CheckAll inspects all plugged-in backends, merges workspace spend from SQLite,
// applies local allowances, and queries live credit APIs where supported (OpenRouter).
func CheckAll(ctx context.Context, dbPath string, opts CheckOptions) []ProviderStatus {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 2 * time.Second}
	}
	if opts.OpenRouterURL == "" {
		opts.OpenRouterURL = "https://openrouter.ai/api/v1/auth/key"
	}

	cfg, _ := LoadConfig(opts.ConfigPath)
	spendByBackend, savedByBackend := loadSpendByBackend(ctx, dbPath)
	home, _ := os.UserHomeDir()

	applyAllowance := func(p *ProviderStatus) {
		if v, ok := cfg.Allowances[p.ID]; ok {
			p.AllowanceUSD = v
			p.HasAllowance = true
		}
	}

	var out []ProviderStatus

	// 1. Local System-1 (MyHarness-Sys1-1.7B-GRPO / llama-server)
	sys1Status := "offline"
	if checkSys1Health(ctx, opts.Sys1BaseURL, opts.HTTPClient) {
		sys1Status = "online"
	}
	out = append(out, ProviderStatus{
		ID:        "sys1",
		Name:      "Sys1 Local 1.7B",
		Status:    sys1Status,
		SpentUSD:  0,
		SavedUSD:  savedByBackend["native"],
		Unlimited: true,
		Note:      "Unlimited ($0)",
	})

	// 2. Codex CLI
	codexStatus := "not-installed"
	if _, err := exec.LookPath("codex"); err == nil {
		codexStatus = "installed"
		if home != "" {
			if _, err := os.Stat(filepath.Join(home, ".codex", "auth.json")); err == nil {
				codexStatus = "logged-in"
			}
		}
		if os.Getenv("OPENAI_API_KEY") != "" && codexStatus == "installed" {
			codexStatus = "key-set"
		}
	}
	codex := ProviderStatus{
		ID:         "codex",
		Name:       "Codex CLI",
		Status:     codexStatus,
		SpentUSD:   spendByBackend["codex"],
		SavedUSD:   savedByBackend["codex"],
		BillingURL: "chatgpt.com/codex/settings/usage",
		Note:       "Sub / check `codex` /status",
	}
	applyAllowance(&codex)
	out = append(out, codex)

	// 3. Claude Code CLI
	claudeStatus := "not-installed"
	if _, err := exec.LookPath("claude"); err == nil {
		claudeStatus = "installed"
		if os.Getenv("ANTHROPIC_API_KEY") != "" {
			claudeStatus = "key-set"
		} else if home != "" {
			if _, err := os.Stat(filepath.Join(home, ".claude")); err == nil {
				claudeStatus = "logged-in"
			}
		}
	} else if os.Getenv("ANTHROPIC_API_KEY") != "" {
		claudeStatus = "key-set"
	}
	claude := ProviderStatus{
		ID:         "claude",
		Name:       "Claude Code",
		Status:     claudeStatus,
		SpentUSD:   spendByBackend["claude"],
		SavedUSD:   savedByBackend["claude"],
		BillingURL: "console.anthropic.com/settings/billing",
		Note:       "Set via /credits set claude <$>",
	}
	applyAllowance(&claude)
	out = append(out, claude)

	// 4. Cursor CLI
	cursorStatus := "not-installed"
	if _, err := exec.LookPath("cursor-agent"); err == nil {
		cursorStatus = "installed"
	} else if _, err := exec.LookPath("cursor"); err == nil {
		cursorStatus = "installed"
	}
	cursor := ProviderStatus{
		ID:         "cursor",
		Name:       "Cursor CLI",
		Status:     cursorStatus,
		SpentUSD:   spendByBackend["cursor"],
		SavedUSD:   savedByBackend["cursor"],
		BillingURL: "cursor.com/settings",
		Note:       "Subscription quota",
	}
	applyAllowance(&cursor)
	out = append(out, cursor)

	// 5. OpenRouter (live balance API when OPENROUTER_API_KEY is set or allowance configured)
	orKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	if _, hasOR := cfg.Allowances["openrouter"]; orKey != "" || hasOR {
		or := ProviderStatus{
			ID:         "openrouter",
			Name:       "OpenRouter",
			Status:     "offline",
			SpentUSD:   spendByBackend["openrouter"],
			BillingURL: "openrouter.ai/credits",
		}
		if orKey != "" {
			or.Status = "key-set"
			if rem, err := fetchOpenRouterRemaining(ctx, opts.OpenRouterURL, orKey, opts.HTTPClient); err == nil {
				or.Status = "live"
				or.LiveRemaining = &rem
			} else {
				or.Note = "API unreachable"
			}
		}
		applyAllowance(&or)
		out = append(out, or)
	}

	// 6. OpenAI direct API key (if set or allowance configured)
	if _, hasOAI := cfg.Allowances["openai"]; os.Getenv("OPENAI_API_KEY") != "" || hasOAI {
		oaiStatus := "no-key"
		if os.Getenv("OPENAI_API_KEY") != "" {
			oaiStatus = "key-set"
		}
		oai := ProviderStatus{
			ID:         "openai",
			Name:       "OpenAI API",
			Status:     oaiStatus,
			SpentUSD:   spendByBackend["openai"],
			BillingURL: "platform.openai.com/settings/organization/billing/overview",
			Note:       "Set via /credits set openai <$>",
		}
		applyAllowance(&oai)
		out = append(out, oai)
	}

	return out
}

func loadSpendByBackend(ctx context.Context, dbPath string) (map[string]float64, map[string]float64) {
	spent := make(map[string]float64)
	saved := make(map[string]float64)
	if dbPath == "" {
		return spent, saved
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return spent, saved
	}
	defer st.Close()

	runs, err := st.ListRuns(ctx, 1000)
	if err != nil {
		return spent, saved
	}
	for _, r := range runs {
		b := strings.ToLower(r.Backend)
		spent[b] += r.CostUSD
		saved[b] += r.CacheSavingsUSD
	}
	return spent, saved
}

func checkSys1Health(ctx context.Context, baseOverride string, client *http.Client) bool {
	base := strings.TrimSuffix(sys1.ResolveBaseURL(baseOverride), "/v1")
	pctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func fetchOpenRouterRemaining(ctx context.Context, url, apiKey string, client *http.Client) (float64, error) {
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var payload struct {
		Data struct {
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
			Usage          float64  `json:"usage"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, err
	}
	if payload.Data.LimitRemaining != nil {
		return *payload.Data.LimitRemaining, nil
	}
	if payload.Data.Limit != nil {
		rem := *payload.Data.Limit - payload.Data.Usage
		if rem < 0 {
			rem = 0
		}
		return rem, nil
	}
	return 0, fmt.Errorf("no limit reported by OpenRouter key")
}
