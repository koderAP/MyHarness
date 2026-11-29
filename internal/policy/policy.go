package policy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Decision is the outcome of a policy check.
type Decision struct {
	Allowed bool
	Rule    string
	Reason  string
}

// Config defines path and command allow/deny rules.
// Users can override/extend defaults via `.harness/policy.json`.
type Config struct {
	DenyWriteGlobs      []string `json:"deny_write_globs"`
	DenyCommandPrefixes []string `json:"deny_command_prefixes"`
	DenyCommandSubstrs  []string `json:"deny_command_substrs"`
}

// Engine evaluates file-write and command-execution requests against policy rules.
type Engine struct {
	cfg Config
}

// DefaultConfig returns safe laptop defaults: never modify .git, secrets, or push remotely.
func DefaultConfig() Config {
	return Config{
		DenyWriteGlobs: []string{
			".git/*",
			".git/**",
			".env",
			".env.*",
			"*.pem",
			"*.key",
			"models/*",
		},
		DenyCommandPrefixes: []string{
			"sudo ",
			"git push",
			"git remote ",
			"rm -rf /",
			"rm -rf ~",
			"mkfs",
			"dd if=",
		},
		DenyCommandSubstrs: []string{
			"| sh",
			"| bash",
			"| zsh",
			"git push ",
			" --force",
		},
	}
}

// NewEngine creates a policy engine with default rules merged with an optional JSON file.
func NewEngine(overridePath string) *Engine {
	cfg := DefaultConfig()
	if overridePath != "" {
		if data, err := os.ReadFile(overridePath); err == nil {
			var custom Config
			if json.Unmarshal(data, &custom) == nil {
				cfg.DenyWriteGlobs = append(cfg.DenyWriteGlobs, custom.DenyWriteGlobs...)
				cfg.DenyCommandPrefixes = append(cfg.DenyCommandPrefixes, custom.DenyCommandPrefixes...)
				cfg.DenyCommandSubstrs = append(cfg.DenyCommandSubstrs, custom.DenyCommandSubstrs...)
			}
		}
	}
	return &Engine{cfg: cfg}
}

// CheckWrite checks whether modifying relPath is permitted.
func (e *Engine) CheckWrite(relPath string) Decision {
	clean := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(relPath), "./"))
	base := filepath.Base(clean)

	for _, g := range e.cfg.DenyWriteGlobs {
		gNorm := filepath.ToSlash(g)
		if gNorm == clean || gNorm == base {
			return Decision{Allowed: false, Rule: g, Reason: fmt.Sprintf("write to %q denied by policy rule %q", clean, g)}
		}
		if strings.HasSuffix(gNorm, "/**") {
			prefix := strings.TrimSuffix(gNorm, "/**") + "/"
			if strings.HasPrefix(clean, prefix) {
				return Decision{Allowed: false, Rule: g, Reason: fmt.Sprintf("write to %q denied by policy rule %q", clean, g)}
			}
		}
		if ok, _ := filepath.Match(gNorm, clean); ok {
			return Decision{Allowed: false, Rule: g, Reason: fmt.Sprintf("write to %q denied by policy rule %q", clean, g)}
		}
		if ok, _ := filepath.Match(gNorm, base); ok {
			return Decision{Allowed: false, Rule: g, Reason: fmt.Sprintf("write to %q denied by policy rule %q", clean, g)}
		}
	}
	return Decision{Allowed: true}
}

// CheckCommand checks whether executing shell command cmd is permitted.
func (e *Engine) CheckCommand(cmd string) Decision {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	for _, p := range e.cfg.DenyCommandPrefixes {
		if strings.HasPrefix(lower, strings.ToLower(p)) {
			return Decision{Allowed: false, Rule: p, Reason: fmt.Sprintf("command denied by policy prefix %q", p)}
		}
	}
	for _, sub := range e.cfg.DenyCommandSubstrs {
		if strings.Contains(lower, strings.ToLower(sub)) {
			return Decision{Allowed: false, Rule: sub, Reason: fmt.Sprintf("command denied by policy pattern %q", sub)}
		}
	}
	return Decision{Allowed: true}
}
