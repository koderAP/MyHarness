package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultStepTimeout = 120 * time.Second
	MaxStepOutputBytes = 8192
)

// Pipeline is a declarative multi-step verification pipeline inspired by Harness CI.
// Discovered at `harness.pipeline.yaml`, `.harness/pipeline.yaml`, or `.harness/pipeline.yml`.
type Pipeline struct {
	Name  string `json:"name"`
	Steps []Step `json:"steps"`
}

// Step defines one shell command stage in the verification pipeline.
type Step struct {
	Name         string `json:"name"`
	Run          string `json:"run"`
	Timeout      string `json:"timeout,omitempty"`       // Go duration string, e.g. "60s", "3m"
	AllowFailure bool   `json:"allow_failure,omitempty"` // if true, failure is logged as warning and pipeline continues
}

// StepResult captures the outcome of executing one pipeline step.
type StepResult struct {
	Name         string `json:"name"`
	Run          string `json:"run"`
	Passed       bool   `json:"passed"`
	AllowedFail  bool   `json:"allowed_fail,omitempty"`
	ExitCode     int    `json:"exit_code"`
	DurationMs   int64  `json:"duration_ms"`
	Output       string `json:"output,omitempty"`
	Error        string `json:"error,omitempty"`
}

// Result summarizes a complete pipeline execution.
type Result struct {
	Name       string       `json:"name"`
	Passed     bool         `json:"passed"`
	DurationMs int64        `json:"duration_ms"`
	Steps      []StepResult `json:"steps"`
}

// CandidatePaths returns the standard pipeline config paths checked in order.
func CandidatePaths(workdir string) []string {
	return []string{
		filepath.Join(workdir, "harness.pipeline.yaml"),
		filepath.Join(workdir, "harness.pipeline.yml"),
		filepath.Join(workdir, ".harness", "pipeline.yaml"),
		filepath.Join(workdir, ".harness", "pipeline.yml"),
		filepath.Join(workdir, ".harness", "pipeline.json"),
	}
}

// Discover finds and parses the first pipeline file in workdir.
// Returns (nil, "", nil) if no pipeline file exists.
func Discover(workdir string) (*Pipeline, string, error) {
	for _, p := range CandidatePaths(workdir) {
		if _, err := os.Stat(p); err == nil {
			pl, err := Load(p)
			return pl, p, err
		}
	}
	return nil, "", nil
}

// Load parses a pipeline file in either JSON or our clean YAML subset.
func Load(path string) (*Pipeline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse parses declarative pipeline YAML or JSON into a Pipeline struct.
func Parse(data []byte) (*Pipeline, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty pipeline file")
	}
	if trimmed[0] == '{' {
		var p Pipeline
		if err := json.Unmarshal(trimmed, &p); err != nil {
			return nil, fmt.Errorf("parse pipeline JSON: %w", err)
		}
		if len(p.Steps) == 0 {
			return nil, fmt.Errorf("pipeline has no steps")
		}
		return &p, nil
	}

	p := &Pipeline{Name: "verify"}
	var cur *Step
	flush := func() {
		if cur != nil && strings.TrimSpace(cur.Run) != "" {
			if cur.Name == "" {
				cur.Name = fmt.Sprintf("step-%d", len(p.Steps)+1)
			}
			p.Steps = append(p.Steps, *cur)
		}
		cur = nil
	}

	lines := strings.Split(strings.ReplaceAll(string(trimmed), "\r\n", "\n"), "\n")
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "steps:") {
			continue
		}
		if strings.HasPrefix(line, "- ") {
			flush()
			cur = &Step{}
			line = strings.TrimSpace(strings.TrimPrefix(line, "- "))
		}
		k, v, ok := splitKV(line)
		if !ok {
			continue
		}
		v = unquote(v)
		if cur == nil {
			if k == "name" {
				p.Name = v
			}
			continue
		}
		switch k {
		case "name":
			cur.Name = v
		case "run":
			cur.Run = v
		case "timeout":
			cur.Timeout = v
		case "allow_failure":
			cur.AllowFailure = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
		}
	}
	flush()

	if len(p.Steps) == 0 {
		return nil, fmt.Errorf("pipeline has no runnable steps")
	}
	return p, nil
}

func splitKV(line string) (string, string, bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	k := strings.ToLower(strings.TrimSpace(line[:idx]))
	v := strings.TrimSpace(line[idx+1:])
	return k, v, true
}

func unquote(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// Run executes all pipeline steps sequentially inside workdir, stopping on the first
// failing required step.
func Run(ctx context.Context, workdir string, p *Pipeline) (*Result, error) {
	if p == nil || len(p.Steps) == 0 {
		return nil, fmt.Errorf("pipeline has no steps")
	}
	res := &Result{
		Name:   p.Name,
		Passed: true,
	}
	t0 := time.Now()

	for _, step := range p.Steps {
		timeout := DefaultStepTimeout
		if step.Timeout != "" {
			if d, err := time.ParseDuration(step.Timeout); err == nil && d > 0 {
				timeout = d
			}
		}
		sctx, cancel := context.WithTimeout(ctx, timeout)
		st := time.Now()

		cmd := exec.CommandContext(sctx, "sh", "-lc", step.Run)
		cmd.Dir = workdir
		out, err := cmd.CombinedOutput()
		cancel()

		sr := StepResult{
			Name:       step.Name,
			Run:        step.Run,
			DurationMs: time.Since(st).Milliseconds(),
			Output:     trimOutput(string(out)),
		}
		if err == nil {
			sr.Passed = true
		} else {
			sr.ExitCode = 1
			if ee, ok := err.(*exec.ExitError); ok {
				sr.ExitCode = ee.ExitCode()
			}
			sr.Error = err.Error()
			if step.AllowFailure {
				sr.AllowedFail = true
			} else {
				res.Passed = false
			}
		}
		res.Steps = append(res.Steps, sr)
		if !res.Passed {
			break
		}
	}

	res.DurationMs = time.Since(t0).Milliseconds()
	return res, nil
}

// FailureSummary formats a compact summary of the first failing step for router escalation handoff.
func (r *Result) FailureSummary() string {
	if r == nil || r.Passed {
		return ""
	}
	for _, s := range r.Steps {
		if !s.Passed && !s.AllowedFail {
			return fmt.Sprintf("pipeline step %q failed (exit %d): %s", s.Name, s.ExitCode, strings.TrimSpace(s.Output))
		}
	}
	return "pipeline failed"
}

func trimOutput(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > MaxStepOutputBytes {
		return "... [truncated]\n" + s[len(s)-MaxStepOutputBytes:]
	}
	return s
}
