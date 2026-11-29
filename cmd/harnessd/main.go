package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/adapter/claude"
	"github.com/myharness/harness/internal/adapter/codex"
	"github.com/myharness/harness/internal/adapter/cursor"
	"github.com/myharness/harness/internal/adapter/native"
	"github.com/myharness/harness/internal/cost"
	"github.com/myharness/harness/internal/daemon"
	"github.com/myharness/harness/internal/store"
)

func main() {
	cwd, _ := os.Getwd()
	workspace := flag.String("workspace", cwd, "workspace root directory")
	dbPath := flag.String("db", "", "SQLite event store path (default <workspace>/.harness/harness.db)")
	sockPath := flag.String("socket", "", "Unix socket path (default <workspace>/.harness/harnessd.sock)")
	flag.Parse()

	absWS, err := filepath.Abs(*workspace)
	if err != nil {
		log.Fatalf("resolve workspace: %v", err)
	}
	if *dbPath == "" {
		*dbPath = filepath.Join(absWS, ".harness", "harness.db")
	}
	if *sockPath == "" {
		*sockPath = filepath.Join(absWS, ".harness", "harnessd.sock")
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("open event store: %v", err)
	}
	defer st.Close()

	prices := cost.LoadPriceTable(filepath.Join(absWS, ".harness", "pricing.json"))
	reg := adapter.NewRegistry()
	reg.Register(codex.New(prices))
	reg.Register(claude.New(prices))
	reg.Register(cursor.New())
	reg.Register(native.New(prices))

	engine := daemon.NewEngine(absWS, st, reg, prices)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if orphans, err := engine.RecoverOnStart(ctx); err != nil {
		log.Printf("warning: recovery check failed: %v", err)
	} else if len(orphans) > 0 {
		log.Printf("recovered %d interrupted run(s) from previous crash: %v", len(orphans), orphans)
	}

	srv := daemon.NewServer(engine, *sockPath)
	fmt.Printf("harnessd listening on %s (db: %s, adapters: %v)\n", *sockPath, *dbPath, reg.List())
	if err := srv.ListenAndServe(ctx); err != nil {
		log.Fatalf("harnessd error: %v", err)
	}
}
