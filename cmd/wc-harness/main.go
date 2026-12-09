// Command wc-harness runs one task from <workspace>/PROMPT.md through an
// OpenAI-compatible model and the tools staged in a wc-tools tree.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/WywySenarios/wc-fuse-client/client"
	"github.com/WywySenarios/wc-harness/src/agent"
	"github.com/WywySenarios/wc-harness/src/config"
	"github.com/WywySenarios/wc-harness/src/events"
	"github.com/WywySenarios/wc-harness/src/llm"
	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/tools"
)

func main() {
	os.Exit(run())
}

// stderr writes a diagnostic to the process error stream.
func stderr(format string, args ...any) {
	if _, err := fmt.Fprintf(os.Stderr, format, args...); err != nil {
		panic(fmt.Sprintf("write stderr: %v", err))
	}
}

func run() int {
	envPath := flag.String("env", ".env", "dotenv file with WC_LLM_* settings")
	toolsDir := flag.String("tools", "tools", "staged tool tree (binaries + manifests/)")
	maxTurns := flag.Int("max-turns", 10, "maximum model turns before aborting")
	fuseSocket := flag.String("fuse-socket", "", "wc-fuse control socket; enables a FUSE workspace when set")
	fuseProject := flag.String("fuse-project", "", "host project root to mount through wc-fuse")
	sessionID := flag.String("session", "", "session id reported to wc-fuse (default: hostname)")
	eventsMode := flag.String("events", "text", "event output: text or jsonl")
	flag.Usage = func() {
		stderr("usage: %s [flags] [workspace]\n\n", filepath.Base(os.Args[0]))
		stderr("Runs the task in <workspace>/PROMPT.md. The workspace defaults to the current directory.\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() > 1 {
		stderr("wc-harness: expected at most one workspace argument\n")
		flag.Usage()
		return 2
	}
	workspace := "."
	if flag.NArg() == 1 {
		workspace = flag.Arg(0)
	}
	if *maxTurns < 1 {
		stderr("wc-harness: -max-turns must be at least 1\n")
		return 2
	}
	if *fuseSocket != "" && *fuseProject == "" {
		stderr("wc-harness: -fuse-project is required with -fuse-socket\n")
		return 2
	}
	if *eventsMode != "text" && *eventsMode != "jsonl" {
		stderr("wc-harness: -events must be text or jsonl\n")
		return 2
	}

	session := *sessionID
	if session == "" {
		hostname, err := os.Hostname()
		if err == nil {
			session = hostname
		}
		if session == "" {
			session = "wc-harness"
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	console := events.New(*eventsMode, os.Stdout, os.Stderr)

	cfg, err := config.Load(*envPath)
	if err != nil {
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}

	st, err := store.Open(ctx, store.Config{
		Host:     cfg.DatabaseHost,
		Port:     cfg.DatabasePort,
		Database: cfg.DatabaseName,
		User:     cfg.DatabaseUser,
		Password: cfg.DatabasePassword,
	})
	if err != nil {
		// @TODO remove: POC fail-closed; target is graceful degradation.
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}
	defer st.Close()

	claimed, err := st.ClaimSession(ctx, session, cfg.Model)
	if err != nil {
		// @TODO remove: POC fail-closed; target is graceful degradation.
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}
	if !claimed {
		stderr("session %s is not pending.\n", session)
		return 0
	}

	dbEmitter := store.NewEmitter(context.WithoutCancel(ctx), st, session)
	emitter := events.Multi(console, dbEmitter)
	emitter.SessionStart(session, cfg.Model)

	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return fail(emitter, st, session, 1, "failed", fmt.Errorf("resolve workspace: %w", err))
	}

	promptData, err := os.ReadFile(filepath.Join(absWorkspace, "PROMPT.md"))
	if err != nil {
		return fail(emitter, st, session, 1, "failed", fmt.Errorf("read PROMPT.md: %w", err))
	}
	prompt := strings.TrimSpace(string(promptData))
	if prompt == "" {
		return fail(emitter, st, session, 1, "failed", errors.New("PROMPT.md is empty"))
	}

	if *fuseSocket != "" {
		fuse := client.New(*fuseSocket, nil)
		mountPoint, err := fuse.Mount(session, *fuseProject)
		if err != nil {
			return fail(emitter, st, session, 1, "failed", fmt.Errorf("mount workspace: %w", err))
		}
		defer func() {
			if err := fuse.Unmount(session, *fuseProject); err != nil {
				stderr("wc-harness: unmount workspace: %v\n", err)
			}
		}()
		absWorkspace = mountPoint
		stderr("==> fuse mount=%s project=%s session=%s\n", mountPoint, *fuseProject, session)
	}

	registry, err := tools.Load(*toolsDir)
	if err != nil {
		return fail(emitter, st, session, 1, "failed", err)
	}

	stderr("==> model=%s workspace=%s tools=%d\n", cfg.Model, absWorkspace, registry.Len())

	runner := &agent.Agent{
		Client: &llm.Client{
			BaseURL:         cfg.BaseURL,
			APIKey:          cfg.APIKey,
			Model:           cfg.Model,
			ReasoningEffort: cfg.ReasoningEffort,
		},
		Tools:     registry,
		Workspace: absWorkspace,
		MaxTurns:  *maxTurns,
		Out:       os.Stdout,
		Log:       os.Stderr,
		Events:    emitter,
	}
	if err := runner.Run(ctx, prompt); err != nil {
		reason := "failed"
		code := 1
		var maxTurns *agent.MaxTurnsError
		switch {
		case errors.Is(err, context.Canceled):
			reason = "interrupted"
			code = 130
		case errors.As(err, &maxTurns):
			reason = "max_turns"
		}
		return fail(emitter, st, session, code, reason, err)
	}

	emitter.TurnEnd("answer")
	if err := dbEmitter.Err(); err != nil {
		// @TODO remove: POC fail-closed; target is log-and-continue.
		stderr("wc-harness: persist events: %v\n", err)
		_ = finishTurn(st, session, "failed")
		return 1
	}
	if err := finishTurn(st, session, "answer"); err != nil {
		stderr("wc-harness: finish turn: %v\n", err)
		return 1
	}
	return 0
}

// fail reports the error, emits the terminal event, and rolls the session up.
func fail(emitter events.Emitter, st *store.Store, session string, code int, reason string, err error) int {
	emitter.Error(err.Error())
	emitter.TurnEnd(reason)
	if finishErr := finishTurn(st, session, reason); finishErr != nil {
		stderr("wc-harness: finish turn: %v\n", finishErr)
	}
	return code
}

// finishTurn uses a fresh timeout so shutdown is not blocked by the run context.
func finishTurn(st *store.Store, session, reason string) error {
	if st == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return st.FinishTurn(ctx, session, reason)
}
