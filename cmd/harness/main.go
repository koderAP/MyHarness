package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/myharness/harness/internal/acp"
	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/adapter/claude"
	"github.com/myharness/harness/internal/adapter/codex"
	"github.com/myharness/harness/internal/adapter/cursor"
	"github.com/myharness/harness/internal/adapter/native"
	"github.com/myharness/harness/internal/attach"
	"github.com/myharness/harness/internal/cache"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/credits"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/export"
	"github.com/myharness/harness/internal/mcp"
	"github.com/myharness/harness/internal/pipeline"
	"github.com/myharness/harness/internal/repomap"
	"github.com/myharness/harness/internal/router"
	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/swarm"
	"github.com/myharness/harness/internal/web"
	"github.com/myharness/harness/internal/worktree"
)

func main() {
	cwd, _ := os.Getwd()
	ws := os.Getenv("HARNESS_WORKSPACE")
	if ws == "" {
		ws = cwd
	}
	absWS, _ := filepath.Abs(ws)
	dbPath := filepath.Join(absWS, ".harness", "harness.db")
	sockPath := filepath.Join(absWS, ".harness", "harnessd.sock")

	if len(os.Args) < 2 {
		if err := cmdHome(absWS, dbPath, sockPath); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "run":
		err = cmdRun(absWS, dbPath, sockPath, args)
	case "route":
		err = cmdRoute(absWS, dbPath, args)
	case "bestof":
		err = cmdBestOf(absWS, dbPath, args)
	case "swarm":
		err = cmdSwarm(absWS, dbPath, args)
	case "cache":
		err = cmdCache(dbPath, args)
	case "web":
		err = cmdWeb(dbPath, args)
	case "resume":
		err = cmdResume(absWS, dbPath, sockPath, args)
	case "status":
		err = cmdStatus(dbPath, sockPath, args)
	case "logs":
		err = cmdLogs(dbPath, sockPath, args)
	case "cost":
		err = cmdCost(dbPath, sockPath, args)
	case "credits":
		err = cmdCredits(dbPath, args)
	case "diff":
		err = cmdDiff(dbPath, sockPath, args)
	case "export-sft":
		err = cmdExportSFT(dbPath, args)
	case "repomap":
		err = cmdRepoMap(absWS, args)
	case "verify":
		err = cmdVerify(absWS, args)
	case "mcp":
		err = cmdMCP(absWS, dbPath)
	case "acp":
		err = cmdACP(absWS, dbPath, args)
	case "cancel":
		err = cmdCancel(sockPath, args)
	case "reproject":
		err = cmdReproject(dbPath, sockPath, args)
	case "recover":
		err = cmdRecover(dbPath)
	case "undo":
		err = cmdUndo(absWS, dbPath, args)
	case "home":
		err = cmdHome(absWS, dbPath, sockPath)
	case "version", "-v", "--version":
		fmt.Printf("MyHarness %s\n", appVersion)
		return
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`harness - cost-aware coding-agent harness CLI

Usage:
  harness run        --prompt "..." [--backend codex|claude|cursor|native] [--mode code|ask|plan|debug] [--model ...] [--base-url ...] [--repomap] [--max-usd 0.50] [--max-tokens 100000] [--timeout 10m] [--sandbox read-only|workspace-write] [--no-worktree] [--quiet]
  harness route      --prompt "..." [--local-model local/myharness-sys1] [--sys1-router] [--acon] [--repomap] [--cheap-model gpt-5-mini] [--escalate-backend codex] [--verify "go test ./..."] [--max-usd 0.35]
  harness bestof     --prompt "..." --candidates "native:local/myharness-sys1,codex:gpt-5.3-codex" [--verify "go test ./..."] [--max-usd 0.35]
  harness web        [--addr 127.0.0.1:7777] (read-only cost & event trace dashboard)
  harness undo       <run_id> (restore run worktree to its latest checkpoint snapshot)
  harness resume     <run_id> [--prompt "..."] [--max-usd 0.50] [--quiet]
  harness status     [run_id]
  harness logs       <run_id> [--follow] [--verbose]
  harness cost       [--run <run_id>]
  harness diff       <runA> <runB>
  harness repomap    [--max-chars 3200]
  harness mcp        (run Harness MCP server over stdio)
  harness acp        [--backend native|codex] [--model local/myharness-sys1] [--max-usd 0.35] (ACP stdio agent for Zed/JetBrains)
  harness export-sft [--out path.jsonl] [--status completed] [--run <run_id>] [--mask]
  harness cancel     <run_id>
  harness reproject  <run_id>
  harness recover    (mark orphaned 'running' runs as interrupted)`)
}

func daemonAvailable(sockPath string) bool {
	var out map[string]any
	return daemon.Call(sockPath, "health", nil, &out) == nil
}

func openEmbedded(ws, dbPath string) (*daemon.Engine, *store.Store, error) {
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, nil, err
	}
	prices := cost.LoadPriceTable(filepath.Join(ws, ".harness", "pricing.json"))
	reg := adapter.NewRegistry()
	reg.Register(codex.New(prices))
	reg.Register(claude.New(prices))
	reg.Register(cursor.New())
	reg.Register(native.New(prices))
	return daemon.NewEngine(ws, st, reg, prices), st, nil
}

func cmdRun(ws, dbPath, sockPath string, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	prompt := fs.String("prompt", "", "task prompt")
	backend := fs.String("backend", "codex", "agent backend (codex|claude|cursor|native)")
	mode := fs.String("mode", "code", "agent mode: code | ask | plan | debug (Roo Code style)")
	model := fs.String("model", "", "model override")
	baseURL := fs.String("base-url", "", "OpenAI-compatible base URL for native backend (default http://127.0.0.1:11434/v1)")
	maxUSD := fs.Float64("max-usd", 0, "hard USD spend cap (0 = unlimited)")
	maxTokens := fs.Int64("max-tokens", 0, "hard total token cap (0 = unlimited)")
	timeout := fs.Duration("timeout", 0, "wall-clock timeout (e.g. 10m)")
	sandbox := fs.String("sandbox", "workspace-write", "permission profile: read-only | workspace-write | full")
	noWorktree := fs.Bool("no-worktree", false, "run directly in workspace instead of an isolated git worktree")
	resumeHandle := fs.String("resume-handle", "", "optional backend session handle to continue an existing thread")
	useRepoMap := fs.Bool("repomap", false, "inject a compact workspace symbol map (~800 tokens) to avoid blind search turns")
	detach := fs.Bool("detach", false, "return immediately when running against harnessd")
	quiet := fs.Bool("quiet", false, "suppress live event stream and print only the final summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prompt == "" && fs.NArg() > 0 {
		*prompt = strings.Join(fs.Args(), " ")
	}
	if *prompt == "" {
		return fmt.Errorf("--prompt is required")
	}
	att := attach.Resolve(context.Background(), ws, *prompt)
	printAttachedItems(att.Items)
	finalPrompt := att.Prompt
	if *useRepoMap && *resumeHandle == "" {
		if rm, err := repomap.Generate(ws, repomap.DefaultMaxChars); err == nil && rm != "" {
			finalPrompt = rm + "\n\nTask:\n" + finalPrompt
		}
	}

	perm := adapter.PermEditWorkspace
	switch *sandbox {
	case "read-only":
		perm = adapter.PermReadOnly
	case "workspace-write", "edit-workspace", "edit+exec":
		perm = adapter.PermEditWorkspace
	case "full":
		perm = adapter.PermFull
	default:
		return fmt.Errorf("invalid --sandbox %q", *sandbox)
	}

	var sysAppend string
	switch strings.ToLower(*mode) {
	case "code", "":
		// default coding mode
	case "ask":
		perm = adapter.PermReadOnly
		sysAppend = "Mode: ASK (read-only). Answer concisely by inspecting files; do not modify any files."
	case "plan":
		perm = adapter.PermReadOnly
		sysAppend = "Mode: PLAN (read-only). Produce a crisp step-by-step implementation plan with exact file paths; do not modify any files."
	case "debug":
		sysAppend = "Mode: DEBUG. Reproduce the failure with run() first, isolate the root cause, apply the minimal fix, and re-run tests to confirm."
	default:
		return fmt.Errorf("invalid --mode %q (want code|ask|plan|debug)", *mode)
	}

	var runEnv map[string]string
	if *baseURL != "" {
		runEnv = map[string]string{"HARNESS_LOCAL_BASE_URL": *baseURL}
	}

	req := daemon.StartRunRequest{
		Backend:      *backend,
		Model:        *model,
		Prompt:       finalPrompt,
		SystemAppend: sysAppend,
		Permissions:  perm,
		NoWorktree:   *noWorktree,
		ResumeHandle: *resumeHandle,
		Images:       att.Images,
		Env:          runEnv,
		Budget: cost.Budget{
			MaxUSD:    *maxUSD,
			MaxTokens: *maxTokens,
			WallMs:    timeout.Milliseconds(),
		},
	}

	var run *store.RunSummary
	if daemonAvailable(sockPath) {
		var out store.RunSummary
		waitRPC := *quiet && !*detach
		err := daemon.Call(sockPath, "run.start", map[string]any{
			"backend":       req.Backend,
			"model":         req.Model,
			"prompt":        req.Prompt,
			"permissions":   req.Permissions,
			"no_worktree":   req.NoWorktree,
			"resume_handle": req.ResumeHandle,
			"images":        req.Images,
			"env":           req.Env,
			"budget":        req.Budget,
			"wait":          waitRPC,
		}, &out)
		if err != nil {
			return err
		}
		run = &out
		if !*detach && !*quiet {
			if err := streamRunEvents(nil, sockPath, true, run.RunID, run.Workdir, true, true); err != nil {
				return err
			}
			var final store.RunSummary
			if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": run.RunID}, &final); err == nil {
				run = &final
			}
		}
	} else {
		engine, st, err := openEmbedded(ws, dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		run, err = engine.StartRun(context.Background(), req, *quiet)
		if err != nil {
			return err
		}
		if !*quiet {
			if err := streamRunEvents(st, "", false, run.RunID, run.Workdir, true, true); err != nil {
				return err
			}
			if final, err := st.GetRun(context.Background(), run.RunID); err == nil && final != nil {
				run = final
			}
		}
	}

	printRunDetail(run)
	return nil
}

func cmdResume(ws, dbPath, sockPath string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: harness resume <run_id> [--prompt \"...\"]")
	}
	runID := args[0]
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	prompt := fs.String("prompt", "", "optional follow-up prompt")
	model := fs.String("model", "", "optional model override")
	maxUSD := fs.Float64("max-usd", 0, "optional USD cap override")
	maxTokens := fs.Int64("max-tokens", 0, "optional token cap override")
	quiet := fs.Bool("quiet", false, "suppress live event stream")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	req := daemon.ResumeRunRequest{
		RunID:  runID,
		Prompt: *prompt,
		Model:  *model,
		Budget: cost.Budget{MaxUSD: *maxUSD, MaxTokens: *maxTokens},
	}

	var run *store.RunSummary
	if daemonAvailable(sockPath) {
		var out store.RunSummary
		err := daemon.Call(sockPath, "run.resume", map[string]any{
			"run_id": req.RunID,
			"prompt": req.Prompt,
			"model":  req.Model,
			"budget": req.Budget,
			"wait":   *quiet,
		}, &out)
		if err != nil {
			return err
		}
		run = &out
		if !*quiet {
			if err := streamRunEvents(nil, sockPath, true, run.RunID, run.Workdir, true, true); err != nil {
				return err
			}
			var final store.RunSummary
			if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": run.RunID}, &final); err == nil {
				run = &final
			}
		}
	} else {
		engine, st, err := openEmbedded(ws, dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		run, err = engine.ResumeRun(context.Background(), req, *quiet)
		if err != nil {
			return err
		}
		if !*quiet {
			if err := streamRunEvents(st, "", false, run.RunID, run.Workdir, true, true); err != nil {
				return err
			}
			if final, err := st.GetRun(context.Background(), run.RunID); err == nil && final != nil {
				run = final
			}
		}
	}
	printRunDetail(run)
	return nil
}

func cmdStatus(dbPath, sockPath string, args []string) error {
	if len(args) > 0 {
		runID := args[0]
		var run *store.RunSummary
		if daemonAvailable(sockPath) {
			var out store.RunSummary
			if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": runID}, &out); err != nil {
				return err
			}
			run = &out
		} else {
			st, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			run, err = st.GetRun(context.Background(), runID)
			if err != nil {
				return err
			}
		}
		if run == nil {
			return fmt.Errorf("run %q not found", runID)
		}
		printRunDetail(run)
		return nil
	}

	var runs []store.RunSummary
	if daemonAvailable(sockPath) {
		if err := daemon.Call(sockPath, "run.list", map[string]int{"limit": 20}, &runs); err != nil {
			return err
		}
	} else {
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		runs, err = st.ListRuns(context.Background(), 20)
		if err != nil {
			return err
		}
	}

	if len(runs) == 0 {
		fmt.Println("No runs recorded yet. Try: harness run --prompt \"...\"")
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN ID\tBACKEND\tMODEL\tSTATUS\tTOKENS (IN/CACHE/OUT)\tCOST\tSAVED")
	for _, r := range runs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d / %d / %d\t$%.4f\t$%.4f\n",
			r.RunID, r.Backend, r.Model, r.Status,
			r.InputTokens, r.CachedInputTokens, r.OutputTokens,
			r.CostUSD, r.CacheSavingsUSD)
	}
	return tw.Flush()
}

func cmdLogs(dbPath, sockPath string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: harness logs <run_id> [--follow] [--verbose]")
	}
	runID := args[0]
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("follow", false, "tail new events until run ends")
	verbose := fs.Bool("verbose", false, "include every intermediate status event")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	var st *store.Store
	var workdir string
	useDaemon := daemonAvailable(sockPath)
	if !useDaemon {
		var err error
		st, err = store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		if r, err := st.GetRun(context.Background(), runID); err == nil && r != nil {
			workdir = r.Workdir
		}
	} else {
		var r store.RunSummary
		if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": runID}, &r); err == nil {
			workdir = r.Workdir
		}
	}

	return streamRunEvents(st, sockPath, useDaemon, runID, workdir, *follow, !*verbose)
}

func streamRunEvents(st *store.Store, sockPath string, useDaemon bool, runID, workdir string, follow, compact bool) error {
	color := useColor()
	var afterSeq int64
	for {
		var evs []events.Event
		if useDaemon {
			if err := daemon.Call(sockPath, "run.events", map[string]any{"run_id": runID, "after_seq": afterSeq}, &evs); err != nil {
				return err
			}
		} else {
			var err error
			evs, err = st.ListEvents(context.Background(), runID, afterSeq)
			if err != nil {
				return err
			}
		}

		ended := false
		for _, ev := range evs {
			afterSeq = ev.Seq
			if line, ok := formatEventLine(ev, workdir, color, compact); ok {
				fmt.Println(line)
			}
			if ev.Kind == events.KindRunEnded {
				ended = true
			}
		}

		if !follow || ended {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func cmdCost(dbPath, sockPath string, args []string) error {
	fs := flag.NewFlagSet("cost", flag.ContinueOnError)
	runID := fs.String("run", "", "filter to a single run_id")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var rows []store.ModelUsageSummary
	if daemonAvailable(sockPath) {
		if err := daemon.Call(sockPath, "cost.summary", map[string]string{"run_id": *runID}, &rows); err != nil {
			return err
		}
	} else {
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		rows, err = st.UsageByModel(context.Background(), *runID)
		if err != nil {
			return err
		}
	}

	if len(rows) == 0 {
		fmt.Println("No usage recorded yet.")
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tRUNS\tINPUT\tCACHED\tCACHE HIT\tOUTPUT\tCOST USD\tCACHE SAVED")
	var totalCost, totalSaved float64
	var totalIn, totalCached, totalOut int64
	for _, m := range rows {
		hitPct := 0.0
		if m.InputTokens > 0 {
			hitPct = 100.0 * float64(m.CachedInputTokens) / float64(m.InputTokens)
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%.1f%%\t%d\t$%.4f\t$%.4f\n",
			m.Model, m.Runs, m.InputTokens, m.CachedInputTokens, hitPct,
			m.OutputTokens, m.CostUSD, m.CacheSavingsUSD)
		totalCost += m.CostUSD
		totalSaved += m.CacheSavingsUSD
		totalIn += m.InputTokens
		totalCached += m.CachedInputTokens
		totalOut += m.OutputTokens
	}
	totalHit := 0.0
	if totalIn > 0 {
		totalHit = 100.0 * float64(totalCached) / float64(totalIn)
	}
	fmt.Fprintf(tw, "TOTAL\t-\t%d\t%d\t%.1f%%\t%d\t$%.4f\t$%.4f\n",
		totalIn, totalCached, totalHit, totalOut, totalCost, totalSaved)
	return tw.Flush()
}

func cmdDiff(dbPath, sockPath string, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: harness diff <runA> <runB>")
	}
	runAID, runBID := args[0], args[1]

	var runA, runB *store.RunSummary
	var filesA, filesB []string
	if daemonAvailable(sockPath) {
		var outA, outB store.RunSummary
		if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": runAID}, &outA); err != nil {
			return err
		}
		if err := daemon.Call(sockPath, "run.get", map[string]string{"run_id": runBID}, &outB); err != nil {
			return err
		}
		if err := daemon.Call(sockPath, "run.files", map[string]string{"run_id": runAID}, &filesA); err != nil {
			return err
		}
		if err := daemon.Call(sockPath, "run.files", map[string]string{"run_id": runBID}, &filesB); err != nil {
			return err
		}
		runA, runB = &outA, &outB
	} else {
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()

		if runA, err = st.GetRun(context.Background(), runAID); err != nil {
			return err
		}
		if runB, err = st.GetRun(context.Background(), runBID); err != nil {
			return err
		}
		if filesA, err = st.ListFilesTouched(context.Background(), runAID); err != nil {
			return err
		}
		if filesB, err = st.ListFilesTouched(context.Background(), runBID); err != nil {
			return err
		}
	}

	if runA == nil || runA.RunID == "" {
		return fmt.Errorf("run %q not found", runAID)
	}
	if runB == nil || runB.RunID == "" {
		return fmt.Errorf("run %q not found", runBID)
	}
	return writeDiffComparison(os.Stdout, runA, filesA, runB, filesB)
}

func writeDiffComparison(w io.Writer, runA *store.RunSummary, filesA []string, runB *store.RunSummary, filesB []string) error {
	cacheHit := func(r *store.RunSummary) float64 {
		if r.InputTokens == 0 {
			return 0
		}
		return 100 * float64(r.CachedInputTokens) / float64(r.InputTokens)
	}
	formatFiles := func(files []string, workdir string) string {
		if len(files) == 0 {
			return "-"
		}
		clean := make([]string, 0, len(files))
		for _, f := range files {
			clean = append(clean, shortPath(f, workdir))
		}
		return strings.Join(clean, ", ")
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "FIELD\t%s\t%s\n", runA.RunID, runB.RunID)
	fmt.Fprintf(tw, "BACKEND\t%s\t%s\n", runA.Backend, runB.Backend)
	fmt.Fprintf(tw, "MODEL\t%s\t%s\n", runA.Model, runB.Model)
	fmt.Fprintf(tw, "STATUS\t%s\t%s\n", runA.Status, runB.Status)
	fmt.Fprintf(tw, "INPUT TOKENS\t%d\t%d\n", runA.InputTokens, runB.InputTokens)
	fmt.Fprintf(tw, "CACHED TOKENS\t%d\t%d\n", runA.CachedInputTokens, runB.CachedInputTokens)
	fmt.Fprintf(tw, "OUTPUT TOKENS\t%d\t%d\n", runA.OutputTokens, runB.OutputTokens)
	fmt.Fprintf(tw, "CACHE HIT\t%.1f%%\t%.1f%%\n", cacheHit(runA), cacheHit(runB))
	fmt.Fprintf(tw, "COST USD\t$%.4f\t$%.4f\n", runA.CostUSD, runB.CostUSD)
	fmt.Fprintf(tw, "CACHE SAVINGS USD\t$%.4f\t$%.4f\n", runA.CacheSavingsUSD, runB.CacheSavingsUSD)
	fmt.Fprintf(tw, "FILES TOUCHED\t%s\t%s\n", formatFiles(filesA, runA.Workdir), formatFiles(filesB, runB.Workdir))
	return tw.Flush()
}

func cmdCancel(sockPath string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: harness cancel <run_id>")
	}
	return daemon.Call(sockPath, "run.cancel", map[string]string{"run_id": args[0]}, nil)
}

func cmdReproject(dbPath, sockPath string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: harness reproject <run_id>")
	}
	runID := args[0]
	var run *store.RunSummary
	if daemonAvailable(sockPath) {
		var out store.RunSummary
		if err := daemon.Call(sockPath, "run.reproject", map[string]string{"run_id": runID}, &out); err != nil {
			return err
		}
		run = &out
	} else {
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.RebuildRunProjection(context.Background(), runID); err != nil {
			return err
		}
		run, err = st.GetRun(context.Background(), runID)
		if err != nil {
			return err
		}
	}
	if run == nil {
		return fmt.Errorf("run %q not found", runID)
	}
	fmt.Printf("Reprojected %s cleanly.\n", run.RunID)
	printRunDetail(run)
	return nil
}

func cmdRoute(ws, dbPath string, args []string) error {
	fs := flag.NewFlagSet("route", flag.ContinueOnError)
	prompt := fs.String("prompt", "", "task prompt")
	localModel := fs.String("local-model", "local/myharness-sys1", "System-1 local model ($0)")
	baseURL := fs.String("base-url", "", "optional OpenAI-compatible base URL for System 1 (default MYHARNESS_SYS1_BASE_URL or http://127.0.0.1:8080/v1)")
	cheapBackend := fs.String("cheap-backend", "", "optional middle-tier cheap-api backend (defaults to escalate-backend)")
	cheapModel := fs.String("cheap-model", "gpt-5-mini", "middle-tier cheap-api model")
	escalateBackend := fs.String("escalate-backend", "codex", "System-2 frontier backend on failure/escalation")
	escalateModel := fs.String("escalate-model", "", "optional System-2 frontier model override")
	verifyCmd := fs.String("verify", "", "optional shell test command to verify System 1 before accepting")
	maxLocalSteps := fs.Int("max-local-steps", 12, "max System-1 steps before escalating")
	useSys1Router := fs.Bool("sys1-router", false, "enable MyHarness-Sys1-1.7B-GRPO Task Router pre-hook")
	useACON := fs.Bool("acon", false, "enable MyHarness-Sys1-1.7B-GRPO ACON Observation Compressor before cloud handoff")
	useRepoMap := fs.Bool("repomap", true, "inject a compact workspace symbol map (~800 tokens, default true)")
	maxUSD := fs.Float64("max-usd", 0.35, "hard USD cap across the routed run")
	maxTokens := fs.Int64("max-tokens", 0, "hard token cap")
	timeout := fs.Duration("timeout", 5*time.Minute, "per-attempt wall-clock timeout")
	sandboxMode := fs.String("sandbox", "workspace-write", "permission profile: read-only | workspace-write | full")
	noWorktree := fs.Bool("no-worktree", false, "run directly in workspace")
	resumeHandle := fs.String("resume-handle", "", "optional backend session handle to continue an existing thread")
	resumeBackend := fs.String("resume-backend", "", "backend that owns --resume-handle")
	alwaysLocal := fs.Bool("always-local", false, "always try System 1 first even on multi-file tasks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prompt == "" && fs.NArg() > 0 {
		*prompt = strings.Join(fs.Args(), " ")
	}
	if *prompt == "" {
		return fmt.Errorf("--prompt is required")
	}

	perm := adapter.PermEditWorkspace
	switch *sandboxMode {
	case "read-only":
		perm = adapter.PermReadOnly
	case "workspace-write", "edit-workspace", "edit+exec":
		perm = adapter.PermEditWorkspace
	case "full":
		perm = adapter.PermFull
	default:
		return fmt.Errorf("invalid --sandbox %q", *sandboxMode)
	}

	engine, st, err := openEmbedded(ws, dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	c := useColor()
	att := attach.Resolve(context.Background(), ws, *prompt)
	printAttachedItems(att.Items)

	class := router.Classify(*prompt)
	fmt.Printf("%s  class=%s  system1=%s  cheap=%s  frontier=%s  sys1-router=%v  acon=%v  cap=$%.2f\n",
		paint(c, ansiCyan, "⇄ route "), class, *localModel, *cheapModel, *escalateBackend, *useSys1Router, *useACON, *maxUSD)

	routePrompt := att.Prompt
	if *useRepoMap && *resumeHandle == "" && class != router.ClassQuestion {
		if rm, err := repomap.Generate(ws, repomap.DefaultMaxChars); err == nil && rm != "" {
			routePrompt = rm + "\n\nTask:\n" + routePrompt
		}
	} else if *useRepoMap && *resumeHandle == "" && len(*prompt) > 24 {
		// Include repo map for real repo questions, skip for trivial greetings like "hi".
		if rm, err := repomap.Generate(ws, repomap.DefaultMaxChars); err == nil && rm != "" {
			routePrompt = rm + "\n\nTask:\n" + routePrompt
		}
	}

	res, err := router.Run(context.Background(), engine, routePrompt, router.Config{
		LocalBackend:    "native",
		LocalModel:      *localModel,
		LocalBaseURL:    *baseURL,
		CheapBackend:    *cheapBackend,
		CheapModel:      *cheapModel,
		EscalateBackend: *escalateBackend,
		EscalateModel:   *escalateModel,
		VerifyCmd:       *verifyCmd,
		MaxLocalSteps:    *maxLocalSteps,
		UseSys1Router:    *useSys1Router,
		UseACON:          *useACON,
		CheckLocalHealth: true,
		Permissions:      perm,
		NoWorktree:      *noWorktree,
		ResumeHandle:    *resumeHandle,
		ResumeBackend:   *resumeBackend,
		Images:          att.Images,
		AlwaysTryLocal:  *alwaysLocal,
		Budget: cost.Budget{
			MaxUSD:    *maxUSD,
			MaxTokens: *maxTokens,
			WallMs:    timeout.Milliseconds(),
		},
	})
	if err != nil {
		return err
	}
	if res.RouterModel != "" && res.RouterModel != "heuristic" {
		fmt.Printf("%s  model=%s  tier=%s  read_only=%v  effort=%s\n",
			paint(c, ansiCyan, "◆ router "), res.RouterModel, res.Tier, res.ReadOnly, res.Effort)
	}
	if res.Escalated {
		extra := ""
		if res.ACONCompressed {
			extra = " [ACON compressed]"
		}
		fmt.Printf("%s  %s%s\n", paint(c, ansiYellow, "↑ escalated"), res.EscalateWhy, extra)
	} else {
		fmt.Printf("%s  solved locally at $0.0000 (no cloud API call)\n", paint(c, ansiGreen, "✓ system1"))
	}
	if res.FinalRun != nil {
		printFinalAnswer(st, res.FinalRun.RunID)
	}
	printRunDetail(res.FinalRun)
	return nil
}

func cmdExportSFT(dbPath string, args []string) error {
	fs := flag.NewFlagSet("export-sft", flag.ContinueOnError)
	outPath := fs.String("out", "", "output JSONL file path (default stdout)")
	statusFilter := fs.String("status", "", "filter by run status (e.g. completed)")
	runID := fs.String("run", "", "export only a single run_id")
	mask := fs.Bool("mask", true, "apply deterministic observation masking to older bulky tool outputs")
	if err := fs.Parse(args); err != nil {
		return err
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	var w io.Writer = os.Stdout
	if *outPath != "" {
		if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
			return err
		}
		f, err := os.Create(*outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}

	n, err := export.ExportSFT(context.Background(), st, w, export.Options{
		RunID:        *runID,
		StatusFilter: *statusFilter,
		ApplyMasking: *mask,
	})
	if err != nil {
		return err
	}
	if *outPath != "" {
		fmt.Printf("Exported %d SFT trajectory(ies) to %s\n", n, *outPath)
	}
	return nil
}

func cmdRepoMap(ws string, args []string) error {
	fs := flag.NewFlagSet("repomap", flag.ContinueOnError)
	maxChars := fs.Int("max-chars", repomap.DefaultMaxChars, "character budget for the generated repo map")
	if err := fs.Parse(args); err != nil {
		return err
	}
	out, err := repomap.Generate(ws, *maxChars)
	if err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}

func cmdMCP(ws, dbPath string) error {
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	srv := &mcp.Server{
		Workspace: ws,
		Store:     st,
	}
	return srv.ServeStdio(context.Background(), os.Stdin, os.Stdout)
}

func cmdACP(ws, dbPath string, args []string) error {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	backend := fs.String("backend", "native", "default backend (native|codex|claude|cursor)")
	model := fs.String("model", "local/myharness-sys1", "default model")
	maxUSD := fs.Float64("max-usd", 0.35, "hard USD spend cap per prompt")
	if err := fs.Parse(args); err != nil {
		return err
	}
	engine, st, err := openEmbedded(ws, dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ag := acp.NewAgent(engine, *backend, *model, *maxUSD)
	return ag.ServeStdio(context.Background(), os.Stdin, os.Stdout)
}

func cmdBestOf(ws, dbPath string, args []string) error {
	fs := flag.NewFlagSet("bestof", flag.ContinueOnError)
	prompt := fs.String("prompt", "", "task prompt")
	candStr := fs.String("candidates", "native:local/myharness-sys1,codex", "comma-separated backend[:model] candidates")
	verifyCmd := fs.String("verify", "", "shell test command to verify each candidate worktree")
	maxUSD := fs.Float64("max-usd", 0.35, "per-candidate hard USD cap")
	timeout := fs.Duration("timeout", 5*time.Minute, "per-candidate timeout")
	useRepoMap := fs.Bool("repomap", true, "inject compact AST repo map")
	noWorktree := fs.Bool("no-worktree", false, "disable worktree isolation (not recommended for parallel writes)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prompt == "" && fs.NArg() > 0 {
		*prompt = strings.Join(fs.Args(), " ")
	}
	if *prompt == "" {
		return fmt.Errorf("--prompt is required")
	}

	cands, err := router.ParseCandidates(*candStr)
	if err != nil {
		return err
	}
	att := attach.Resolve(context.Background(), ws, *prompt)
	printAttachedItems(att.Items)
	finalPrompt := att.Prompt
	if *useRepoMap {
		if rm, err := repomap.Generate(ws, repomap.DefaultMaxChars); err == nil && rm != "" {
			finalPrompt = rm + "\n\nTask:\n" + finalPrompt
		}
	}

	engine, st, err := openEmbedded(ws, dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	fmt.Printf("Running Best-of-%d across %s ...\n", len(cands), *candStr)
	res, err := router.RunBestOf(context.Background(), engine, finalPrompt, router.BestOfConfig{
		Candidates: cands,
		VerifyCmd:  *verifyCmd,
		NoWorktree: *noWorktree,
		Budget: cost.Budget{
			MaxUSD: *maxUSD,
			WallMs: timeout.Milliseconds(),
		},
	})
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "CANDIDATE\tRUN ID\tSTATUS\tVERIFY\tCOST\tBRANCH")
	for _, c := range res.Candidates {
		rid, status, branch := "-", "error", "-"
		var costUSD float64
		if c.Run != nil {
			rid = c.Run.RunID
			status = c.Run.Status
			costUSD = c.Run.CostUSD
			if c.Run.Branch != "" {
				branch = c.Run.Branch
			}
		}
		vStr := "FAIL"
		if c.VerifyPassed {
			vStr = "PASS"
		}
		fmt.Fprintf(tw, "%s:%s\t%s\t%s\t%s\t$%.4f\t%s\n",
			c.Spec.Backend, c.Spec.Model, rid, status, vStr, costUSD, branch)
	}
	_ = tw.Flush()

	if res.Winner != nil && res.Winner.Run != nil {
		fmt.Printf("\nWinner (cheapest passing): %s (%s:%s, $%.4f, branch=%s)\n",
			res.Winner.Run.RunID, res.Winner.Spec.Backend, res.Winner.Spec.Model,
			res.Winner.Run.CostUSD, res.Winner.Run.Branch)
	} else {
		fmt.Println("\nNo candidate passed verification.")
	}
	return nil
}

func cmdWeb(dbPath string, args []string) error {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:7777", "listen address for read-only web dashboard")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	srv := &web.Server{Store: st}
	fmt.Printf("MyHarness dashboard listening on http://%s (db: %s)\n", *addr, dbPath)
	return http.ListenAndServe(*addr, srv.Handler())
}

func cmdRecover(dbPath string) error {
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ids, err := st.MarkOrphanedRunsInterrupted(context.Background())
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		fmt.Println("No orphaned running runs found.")
		return nil
	}
	fmt.Printf("Marked %d orphaned run(s) as interrupted: %v\n", len(ids), ids)
	return nil
}

func cmdUndo(ws, dbPath string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: harness undo <run_id>")
	}
	runID := args[0]
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	run, err := st.GetRun(context.Background(), runID)
	if err != nil || run == nil {
		return fmt.Errorf("run %q not found", runID)
	}
	cp, err := st.LatestCheckpoint(context.Background(), runID)
	if err != nil || cp == nil || cp.GitSHA == "" {
		return fmt.Errorf("run %q has no git checkpoint snapshot to restore", runID)
	}
	if _, err := os.Stat(run.Workdir); err != nil {
		return fmt.Errorf("worktree %s no longer exists on disk (checkpoint SHA: %s)", run.Workdir, cp.GitSHA)
	}
	mgr := worktree.NewManager(ws)
	if err := mgr.Restore(context.Background(), run.Workdir, cp.GitSHA); err != nil {
		return err
	}
	fmt.Printf("Restored %s worktree (%s) to checkpoint %s (seq #%d)\n", runID, run.Workdir, cp.GitSHA[:8], cp.Seq)
	return nil
}


func cmdCredits(dbPath string, args []string) error {
	c := useColor()
	cfgPath := credits.DefaultConfigPath()

	if len(args) >= 1 {
		switch strings.ToLower(args[0]) {
		case "set":
			if len(args) != 3 {
				return fmt.Errorf("usage: /credits set <provider> <usd>  (e.g. /credits set claude 25.00)")
			}
			var usd float64
			if _, err := fmt.Sscanf(strings.TrimPrefix(args[2], "$"), "%f", &usd); err != nil || usd < 0 {
				return fmt.Errorf("invalid USD amount %q", args[2])
			}
			if err := credits.SetAllowance(cfgPath, args[1], usd); err != nil {
				return err
			}
			fmt.Printf("  %s set %s credit allowance to $%.2f (%s)\n",
				paint(c, ansiGreen, "✓"), paint(c, ansiBold, strings.ToLower(args[1])), usd, cfgPath)
			return nil
		case "clear", "unset", "rm":
			if len(args) != 2 {
				return fmt.Errorf("usage: /credits clear <provider>")
			}
			if err := credits.ClearAllowance(cfgPath, args[1]); err != nil {
				return err
			}
			fmt.Printf("  %s cleared credit allowance for %s\n", paint(c, ansiGreen, "✓"), strings.ToLower(args[1]))
			return nil
		}
	}

	rows := credits.CheckAll(context.Background(), dbPath, credits.CheckOptions{
		ConfigPath: cfgPath,
	})

	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n",
		paint(c, ansiDim, "PROVIDER"),
		paint(c, ansiDim, "STATUS"),
		paint(c, ansiDim, "SPENT"),
		paint(c, ansiDim, "REMAINING / QUOTA"),
		paint(c, ansiDim, "BILLING PAGE"))
	for _, r := range rows {
		stCol := ansiDim
		dot := "○"
		switch r.Status {
		case "online", "logged-in", "live", "key-set":
			stCol = ansiGreen
			dot = "●"
		case "installed":
			stCol = ansiYellow
			dot = "◐"
		}
		remStr := r.RemainingDisplay()
		if r.Unlimited || r.LiveRemaining != nil {
			remStr = paint(c, ansiGreen, remStr)
		} else if r.HasAllowance {
			remStr = paint(c, ansiCyan, remStr)
		} else {
			remStr = paint(c, ansiDim, remStr)
		}
		billing := r.BillingURL
		if billing == "" {
			billing = "local ($0)"
		}
		fmt.Fprintf(tw, "  %s\t%s\t$%.4f\t%s\t%s\n",
			paint(c, ansiBold, r.Name),
			paint(c, stCol, dot+" "+r.Status),
			r.SpentUSD,
			remStr,
			paint(c, ansiDim, billing))
	}
	_ = tw.Flush()
	fmt.Printf("\n  %s\n", paint(c, ansiDim, "Tip: set your known balance with `/credits set <codex|claude|openai> <usd>` to track remaining $ automatically."))
	return nil
}

func cmdVerify(ws string, args []string) error {
	c := useColor()
	var pl *pipeline.Pipeline
	var path string
	var err error
	if len(args) > 0 && args[0] != "" {
		path = args[0]
		pl, err = pipeline.Load(path)
	} else {
		pl, path, err = pipeline.Discover(ws)
	}
	if err != nil {
		return err
	}
	if pl == nil {
		return fmt.Errorf("no pipeline file found (create harness.pipeline.yaml or .harness/pipeline.yaml)")
	}

	fmt.Printf("%s  running pipeline %s (%s, %d step(s))...\n",
		paint(c, ansiCyan, "▶ verify"), paint(c, ansiBold, pl.Name), shortPath(path, ws), len(pl.Steps))

	res, err := pipeline.Run(context.Background(), ws, pl)
	if err != nil {
		return err
	}
	for _, s := range res.Steps {
		icon := paint(c, ansiGreen, "✓")
		if !s.Passed {
			if s.AllowedFail {
				icon = paint(c, ansiYellow, "⚠")
			} else {
				icon = paint(c, ansiRed, "✗")
			}
		}
		fmt.Printf("  %s %-18s %s  %s\n",
			icon,
			paint(c, ansiBold, s.Name),
			paint(c, ansiDim, fmt.Sprintf("%dms", s.DurationMs)),
			paint(c, ansiDim, cleanShellCmd(s.Run)))
		if !s.Passed && s.Output != "" {
			lines := strings.Split(s.Output, "\n")
			if len(lines) > 12 {
				lines = lines[len(lines)-12:]
			}
			for _, l := range lines {
				fmt.Printf("      %s\n", paint(c, ansiDim, l))
			}
		}
	}
	if !res.Passed {
		return fmt.Errorf("pipeline %q failed (%dms)", res.Name, res.DurationMs)
	}
	fmt.Printf("  %s pipeline %s passed in %dms\n", paint(c, ansiGreen, "✓"), pl.Name, res.DurationMs)
	return nil
}

func cmdSwarm(ws, dbPath string, args []string) error {
	fs := flag.NewFlagSet("swarm", flag.ContinueOnError)
	goal := fs.String("goal", "", "high-level goal for the swarm")
	tasksRaw := fs.String("tasks", "", "optional ';;'-separated parallel shard tasks (each runs in its own git worktree)")
	explorerBackend := fs.String("explorer-backend", "codex", "backend for parallel read-only explorers")
	coderBackend := fs.String("coder-backend", "codex", "backend for isolated writer worker(s)")
	maxUSD := fs.Float64("max-usd", 1.00, "shared hard USD spend cap across the entire swarm")
	timeout := fs.Duration("timeout", 5*time.Minute, "per-worker wall-clock timeout")
	noWorktree := fs.Bool("no-worktree", false, "disable worktree isolation")
	runPipeline := fs.Bool("verify", true, "auto-run harness.pipeline.yaml on each coder worktree")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *goal == "" && fs.NArg() > 0 {
		*goal = strings.Join(fs.Args(), " ")
	}
	var tasks []string
	if strings.TrimSpace(*tasksRaw) != "" {
		for _, t := range strings.Split(*tasksRaw, ";;") {
			if s := strings.TrimSpace(t); s != "" {
				tasks = append(tasks, s)
			}
		}
	}
	if *goal == "" && len(tasks) == 0 {
		return fmt.Errorf("--goal or --tasks is required")
	}

	engine, st, err := openEmbedded(ws, dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	c := useColor()
	modeDesc := "2 parallel explorers → isolated coder + verify"
	if len(tasks) > 0 {
		modeDesc = fmt.Sprintf("%d parallel isolated-worktree workers", len(tasks))
	}
	fmt.Printf("%s  %s  cap=$%.2f\n", paint(c, ansiCyan, "⬡ swarm "), modeDesc, *maxUSD)

	res, err := swarm.Run(context.Background(), engine, swarm.Config{
		Goal:            *goal,
		Tasks:           tasks,
		ExplorerBackend: *explorerBackend,
		CoderBackend:    *coderBackend,
		MaxTotalUSD:     *maxUSD,
		Timeout:         *timeout,
		NoWorktree:      *noWorktree,
		RunPipeline:     *runPipeline,
	})
	if err != nil {
		return err
	}

	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n",
		paint(c, ansiDim, "WORKER"),
		paint(c, ansiDim, "ROLE"),
		paint(c, ansiDim, "STATUS"),
		paint(c, ansiDim, "COST"),
		paint(c, ansiDim, "VERIFY"),
		paint(c, ansiDim, "BRANCH / RUN"))
	allWorkers := append(append([]swarm.WorkerResult{}, res.Explorers...), res.Workers...)
	for _, w := range allWorkers {
		status, branch, verify := "error", "-", "-"
		var costUSD float64
		if w.Run != nil {
			status = w.Run.Status
			costUSD = w.Run.CostUSD
			branch = w.Run.Branch
			if branch == "" {
				branch = w.Run.RunID
			}
		}
		if w.Role == "coder" && *runPipeline {
			if w.VerifyPassed {
				verify = paint(c, ansiGreen, "pass")
			} else if w.VerifyDetail != "" {
				verify = paint(c, ansiRed, "fail")
			}
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t$%.4f\t%s\t%s\n",
			paint(c, ansiBold, w.Name), w.Role, status, costUSD, verify, branch)
	}
	_ = tw.Flush()
	fmt.Printf("\n  %s total=$%.4f  elapsed=%dms\n", paint(c, ansiDim, "Swarm complete:"), res.TotalCostUSD, res.DurationMs)

	for _, w := range res.Workers {
		if w.Summary != "" {
			fmt.Printf("\n%s [%s] %s\n", paint(c, ansiBold+ansiBlue, "◆"), w.Name, w.Summary)
		}
	}
	return nil
}

func cmdCache(dbPath string, args []string) error {
	c := useColor()
	st, err := cache.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	if len(args) > 0 && strings.EqualFold(args[0], "clear") {
		ns := ""
		if len(args) > 1 {
			ns = args[1]
		}
		n, err := st.Clear(context.Background(), ns)
		if err != nil {
			return err
		}
		fmt.Printf("  %s cleared %d SQLite KV cache entries\n", paint(c, ansiGreen, "✓"), n)
		return nil
	}

	stats, err := st.Stats(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("\n  %s  entries=%d  hits=%d  size=%.1f KB\n",
		paint(c, ansiCyan, "◆ SQLite KV Cache"),
		stats.TotalEntries,
		stats.TotalHits,
		float64(stats.TotalBytes)/1024.0)
	for ns, cnt := range stats.ByNamespace {
		fmt.Printf("    %-14s %d entries\n", ns, cnt)
	}
	fmt.Printf("  %s\n", paint(c, ansiDim, "Tip: run `/cache clear` to flush cached OCR/PDF and KV slot entries."))
	return nil
}
