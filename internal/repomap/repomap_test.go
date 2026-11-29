package repomap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateRepoMapGoAndPython(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "internal", "cost"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "evals"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Should be skipped
	if err := os.MkdirAll(filepath.Join(ws, ".harness"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(ws, ".harness", "ignored.go"), []byte("package x\nfunc Secret() {}\n"), 0o644)

	goSrc := `package cost
type BudgetEnforcer struct{}
func NewBudgetEnforcer() *BudgetEnforcer { return nil }
func (b *BudgetEnforcer) Record() {}
func privateHelper() {}
`
	if err := os.WriteFile(filepath.Join(ws, "internal", "cost", "budget.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	pySrc := "class MyHarnessAgent:\n    pass\ndef run_eval():\n    pass\n"
	if err := os.WriteFile(filepath.Join(ws, "evals", "agent.py"), []byte(pySrc), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := Generate(ws, 2000)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, want := range []string{
		"internal/cost/budget.go:",
		"type BudgetEnforcer",
		"NewBudgetEnforcer()",
		"BudgetEnforcer.Record()",
		"evals/agent.py:",
		"MyHarnessAgent",
		"run_eval",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("repo map missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "privateHelper") || strings.Contains(got, "Secret") {
		t.Errorf("repo map leaked private or .harness symbol:\n%s", got)
	}
}
