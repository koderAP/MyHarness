package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndRunPipelineYAML(t *testing.T) {
	ws := t.TempDir()
	yamlCfg := `
name: sample-ci
steps:
  - name: check-echo
    run: "echo hello-pipeline"
    timeout: 10s
  - name: soft-warn
    run: "echo soft-fail && exit 1"
    allow_failure: true
  - name: final-ok
    run: "echo all-good"
`
	if err := os.WriteFile(filepath.Join(ws, "harness.pipeline.yaml"), []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	pl, path, err := Discover(ws)
	if err != nil || pl == nil {
		t.Fatalf("Discover failed: pl=%v err=%v", pl, err)
	}
	if !strings.HasSuffix(path, "harness.pipeline.yaml") || len(pl.Steps) != 3 {
		t.Fatalf("unexpected pipeline: path=%s steps=%d", path, len(pl.Steps))
	}

	res, err := Run(context.Background(), ws, pl)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected pipeline to pass despite allow_failure step, got %+v", res)
	}
	if len(res.Steps) != 3 || !res.Steps[1].AllowedFail || !res.Steps[2].Passed {
		t.Fatalf("unexpected step results: %+v", res.Steps)
	}
}

func TestPipelineStopsOnRequiredFailure(t *testing.T) {
	ws := t.TempDir()
	pl, err := Parse([]byte(`
name: fail-fast
steps:
  - name: unit-fail
    run: "echo boom-error && exit 2"
  - name: never-runs
    run: "echo should-not-run"
`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), ws, pl)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed {
		t.Fatalf("expected pipeline failure")
	}
	if len(res.Steps) != 1 || res.Steps[0].ExitCode != 2 {
		t.Fatalf("expected fail-fast after step 1 with exit 2, got %+v", res.Steps)
	}
	if !strings.Contains(res.FailureSummary(), "boom-error") {
		t.Fatalf("unexpected FailureSummary: %q", res.FailureSummary())
	}
}
