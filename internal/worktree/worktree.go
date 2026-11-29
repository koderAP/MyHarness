package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Manager owns git worktrees and hidden checkpoint refs for a workspace repository.
type Manager struct {
	repoRoot string
	baseDir  string // e.g. <repoRoot>/.harness/worktrees
}

// Worktree describes an isolated git checkout created for a single run.
type Worktree struct {
	RunID  string
	TaskID string
	Path   string
	Branch string
}

// NewManager creates a worktree manager rooted at repoRoot.
func NewManager(repoRoot string) *Manager {
	return &Manager{
		repoRoot: repoRoot,
		baseDir:  filepath.Join(repoRoot, ".harness", "worktrees"),
	}
}

// IsGitRepoWithHead returns true if repoRoot is a git repository with a valid HEAD commit.
func (m *Manager) IsGitRepoWithHead(ctx context.Context) bool {
	_, err := m.git(ctx, m.repoRoot, "rev-parse", "--verify", "HEAD")
	return err == nil
}

// Create provisions a fresh git worktree on branch `harness/<taskID>/<runID>`.
func (m *Manager) Create(ctx context.Context, taskID, runID string) (*Worktree, error) {
	if !m.IsGitRepoWithHead(ctx) {
		return nil, fmt.Errorf("repository %s has no HEAD commit (make an initial commit or pass --no-worktree)", m.repoRoot)
	}
	if err := os.MkdirAll(m.baseDir, 0o755); err != nil {
		return nil, fmt.Errorf("create worktree base dir: %w", err)
	}

	wtPath := filepath.Join(m.baseDir, runID)
	branch := fmt.Sprintf("harness/%s/%s", sanitizeRef(taskID), sanitizeRef(runID))

	if _, err := m.git(ctx, m.repoRoot, "worktree", "add", "-b", branch, wtPath, "HEAD"); err != nil {
		return nil, fmt.Errorf("git worktree add: %w", err)
	}
	return &Worktree{
		RunID:  runID,
		TaskID: taskID,
		Path:   wtPath,
		Branch: branch,
	}, nil
}

// Checkpoint captures the full working-tree state (including untracked files)
// into a git commit stored under the hidden ref `refs/harness/<runID>/<seq>`
// without mutating the branch's commit history or leaving dirty index state.
func (m *Manager) Checkpoint(ctx context.Context, wtPath, runID string, seq int64, message string) (sha string, ref string, err error) {
	// Use a temporary index file so we never touch the user's or agent's staging area.
	tmpIdx, err := os.CreateTemp("", "harness-idx-*")
	if err != nil {
		return "", "", err
	}
	tmpIdxPath := tmpIdx.Name()
	_ = tmpIdx.Close()
	_ = os.Remove(tmpIdxPath)
	defer os.Remove(tmpIdxPath)

	env := append(os.Environ(), "GIT_INDEX_FILE="+tmpIdxPath)

	// Read current HEAD into temp index if HEAD exists.
	parentSHA, _ := m.gitEnv(ctx, wtPath, env, "rev-parse", "--verify", "HEAD")
	parentSHA = strings.TrimSpace(parentSHA)

	if _, err := m.gitEnv(ctx, wtPath, env, "add", "-A"); err != nil {
		return "", "", fmt.Errorf("checkpoint git add: %w", err)
	}
	treeSHA, err := m.gitEnv(ctx, wtPath, env, "write-tree")
	if err != nil {
		return "", "", fmt.Errorf("checkpoint write-tree: %w", err)
	}
	treeSHA = strings.TrimSpace(treeSHA)

	commitArgs := []string{"commit-tree", treeSHA, "-m", message}
	if parentSHA != "" {
		commitArgs = []string{"commit-tree", treeSHA, "-p", parentSHA, "-m", message}
	}
	// Ensure git author/committer are set even in minimal CI environments.
	commitEnv := append(env,
		"GIT_AUTHOR_NAME=MyHarness",
		"GIT_AUTHOR_EMAIL=harness@local",
		"GIT_COMMITTER_NAME=MyHarness",
		"GIT_COMMITTER_EMAIL=harness@local",
	)
	commitSHA, err := m.gitEnv(ctx, wtPath, commitEnv, commitArgs...)
	if err != nil {
		return "", "", fmt.Errorf("checkpoint commit-tree: %w", err)
	}
	commitSHA = strings.TrimSpace(commitSHA)

	ref = fmt.Sprintf("refs/harness/%s/%d", sanitizeRef(runID), seq)
	if _, err := m.git(ctx, wtPath, "update-ref", ref, commitSHA); err != nil {
		return "", "", fmt.Errorf("checkpoint update-ref: %w", err)
	}
	return commitSHA, ref, nil
}

// Restore resets a worktree to a previously recorded checkpoint commit SHA.
func (m *Manager) Restore(ctx context.Context, wtPath, gitSHA string) error {
	if _, err := m.git(ctx, wtPath, "reset", "--hard", gitSHA); err != nil {
		return fmt.Errorf("restore reset: %w", err)
	}
	if _, err := m.git(ctx, wtPath, "clean", "-fd"); err != nil {
		return fmt.Errorf("restore clean: %w", err)
	}
	return nil
}

// DiffStat returns a compact summary of modified files in wtPath relative to HEAD.
func (m *Manager) DiffStat(ctx context.Context, wtPath string) (string, error) {
	out, err := m.git(ctx, wtPath, "status", "--short")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Remove deletes a worktree directory and unregisters it from git.
func (m *Manager) Remove(ctx context.Context, wtPath string) error {
	_, err := m.git(ctx, m.repoRoot, "worktree", "remove", "--force", wtPath)
	return err
}

func (m *Manager) git(ctx context.Context, dir string, args ...string) (string, error) {
	return m.gitEnv(ctx, dir, nil, args...)
}

func (m *Manager) gitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func sanitizeRef(s string) string {
	r := strings.NewReplacer(" ", "-", "/", "-", "..", "-", ":", "-")
	return r.Replace(s)
}
