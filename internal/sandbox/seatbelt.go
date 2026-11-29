package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const seatbeltBin = "/usr/bin/sandbox-exec"

// Mode controls filesystem and network restrictions for sandboxed subprocesses.
type Mode string

const (
	ModeReadOnly      Mode = "read-only"
	ModeWorkspaceOnly Mode = "workspace-write"
	ModeFull          Mode = "full"
)

// Command builds an *exec.Cmd wrapped in macOS Seatbelt (/usr/bin/sandbox-exec)
// when running on darwin with ModeReadOnly or ModeWorkspaceOnly.
// On non-macOS platforms or ModeFull, it returns a direct command.
func Command(ctx context.Context, mode Mode, workdir, shellCmd string) *exec.Cmd {
	if runtime.GOOS != "darwin" || mode == ModeFull {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", shellCmd)
		cmd.Dir = workdir
		return cmd
	}
	if _, err := os.Stat(seatbeltBin); err != nil {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", shellCmd)
		cmd.Dir = workdir
		return cmd
	}

	profile := BuildSeatbeltProfile(mode, workdir)
	cmd := exec.CommandContext(ctx, seatbeltBin, "-p", profile, "/bin/sh", "-c", shellCmd)
	cmd.Dir = workdir
	return cmd
}

// BuildSeatbeltProfile generates a restrictive SBPL profile that denies writes outside
// the workspace and temp directories, and blocks outbound network access by default.
func BuildSeatbeltProfile(mode Mode, workdir string) string {
	absWorkdir, err := filepath.Abs(workdir)
	if err != nil {
		absWorkdir = workdir
	}
	// Resolve symlinks (e.g. /var -> /private/var on macOS) so Seatbelt subpath matches.
	if resolved, err := filepath.EvalSymlinks(absWorkdir); err == nil {
		absWorkdir = resolved
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	// Deny all file writes and outbound network by default, then allow explicit roots.
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(deny network-outbound)\n")
	b.WriteString("(allow file-write* (literal \"/dev/null\"))\n")
	b.WriteString("(allow file-write* (subpath \"/private/tmp\") (subpath \"/tmp\"))\n")
	if tmpDir := os.TempDir(); tmpDir != "" {
		if resolved, err := filepath.EvalSymlinks(tmpDir); err == nil {
			tmpDir = resolved
		}
		fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", tmpDir)
	}
	if mode == ModeWorkspaceOnly && absWorkdir != "" {
		fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", absWorkdir)
	}
	return b.String()
}
