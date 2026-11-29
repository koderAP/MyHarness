package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorktreeCreateCheckpointAndRestore(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "-m", "initial")

	mgr := NewManager(repo)
	if !mgr.IsGitRepoWithHead(ctx) {
		t.Fatalf("expected IsGitRepoWithHead=true")
	}

	wt, err := mgr.Create(ctx, "task-1", "run-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer mgr.Remove(ctx, wt.Path)

	// Modify file in worktree and create checkpoint.
	target := filepath.Join(wt.Path, "hello.txt")
	if err := os.WriteFile(target, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, ref, err := mgr.Checkpoint(ctx, wt.Path, "run-1", 5, "checkpoint seq 5")
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if sha == "" || !strings.HasPrefix(ref, "refs/harness/run-1/5") {
		t.Fatalf("unexpected checkpoint sha=%q ref=%q", sha, ref)
	}

	// Mutate further, then restore to checkpoint.
	if err := os.WriteFile(target, []byte("v3-bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Restore(ctx, wt.Path, sha); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2\n" {
		t.Fatalf("after restore got %q, want %q", string(got), "v2\n")
	}
}
