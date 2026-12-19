// Command wc-harness claims sessions from Postgres and runs each one through an
// OpenAI-compatible model and the tools staged in a wc-tools tree.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/WywySenarios/wc-fuse-client/client"
	"github.com/WywySenarios/wc-harness/src/agent"
	"github.com/WywySenarios/wc-harness/src/config"
	"github.com/WywySenarios/wc-harness/src/events"
	"github.com/WywySenarios/wc-harness/src/llm"
	"github.com/WywySenarios/wc-harness/src/mcp"
	"github.com/WywySenarios/wc-harness/src/plan"
	"github.com/WywySenarios/wc-harness/src/projects"
	"github.com/WywySenarios/wc-harness/src/providers"
	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/task"
	"github.com/WywySenarios/wc-harness/src/tools"
	wclog "github.com/WywySenarios/wc-log/log"
)

// sessionOptions is the state shared by every session a worker runs.
type sessionOptions struct {
	workspace       string
	promptPath      string
	agentsDir       string
	maxTurns        int
	fuseSocket      string
	projectRoster   *projects.Roster
	cfg             config.Config
	providersConfig *providers.Config
	registry        *tools.Registry
	mcpConfig       *mcp.Config
	store           *store.Store
	console         events.Emitter
	logger          *wclog.Logger
	workerID        string
}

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
	envPath := flag.String("env", ".env", "dotenv file with WC_* settings")
	toolsDir := flag.String("tools", "tools", "staged tool tree (binaries + manifests/)")
	maxTurns := flag.Int("max-turns", 10, "maximum model turns before aborting")
	maxConcurrency := flag.Int("max-concurrency", 2, "maximum sessions run concurrently per worker pod")
	fuseSocket := flag.String("fuse-socket", "", "wc-fuse control socket; enables a FUSE workspace when set")
	projectsDir := flag.String("projects-dir", "", "project roster directory (projects.yaml name -> host root map)")
	sessionID := flag.String("session", "", "run exactly this session and exit; empty starts the worker loop")
	promptPath := flag.String("prompt", "", "fallback prompt file for sessions without chat messages (default: <workspace>/PROMPT.md)")
	agentsDir := flag.String("agents-dir", "", "agent roster directory (agents.yaml plus prompt files)")
	mcpConfigPath := flag.String("mcp-config", "", "MCP server config; empty disables MCP tools")
	eventsMode := flag.String("events", "text", "event output: text or jsonl")
	flag.Usage = func() {
		stderr("usage: %s [flags] [workspace]\n\n", filepath.Base(os.Args[0]))
		stderr("Runs sessions from Postgres against the workspace. The workspace defaults to the current directory.\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() > 1 {
		stderr("wc-harness: expected at most one workspace argument\n")
		flag.Usage()
		return 2
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" || !filepath.IsAbs(configHome) {
		stderr("wc-harness: XDG_CONFIG_HOME must be set to an absolute path\n")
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
	if *maxConcurrency < 1 {
		stderr("wc-harness: -max-concurrency must be at least 1\n")
		return 2
	}
	if *fuseSocket != "" && *projectsDir == "" {
		stderr("wc-harness: -projects-dir is required with -fuse-socket\n")
		return 2
	}
	if *eventsMode != "text" && *eventsMode != "jsonl" {
		stderr("wc-harness: -events must be text or jsonl\n")
		return 2
	}
	if *promptPath == "" {
		*promptPath = filepath.Join(workspace, "PROMPT.md")
	}
	if *agentsDir == "" {
		stderr("wc-harness: -agents-dir is required\n")
		return 2
	}

	oneShot := *sessionID != ""

	var projectRoster *projects.Roster
	if *projectsDir != "" {
		roster, err := projects.Load(*projectsDir)
		if err != nil {
			stderr("wc-harness: %v\n", err)
			return 1
		}
		projectRoster = roster
	}

	console := events.New(*eventsMode, os.Stdout, os.Stderr)

	cfg, err := config.Load(*envPath)
	if err != nil {
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}
	providerConfig, err := providers.Load(cfg.ProvidersPath)
	if err != nil {
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}
	registry, err := tools.Load(*toolsDir)
	if err != nil {
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}
	mcpConfig, err := mcp.Load(*mcpConfigPath)
	if err != nil {
		console.Error(err.Error())
		console.TurnEnd("failed")
		return 1
	}

	worker := workerID()

	// Telemetry is optional: an empty endpoint keeps the harness on its
	// existing stderr events, and a logger that fails to start must not stop a
	// session.
	logger, logErr := openTelemetry(cfg)
	if logErr != nil {
		stderr("wc-harness: telemetry disabled: %v\n", logErr)
	}
	if logger != nil {
		defer func() { _ = logger.Shutdown() }()
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	stopCh := make(chan struct{})
	runs := newRunTracker()

	// The first signal drains: stop claiming and let the in-flight sessions finish.
	// The second signal cancels them. One-shot mode cancels immediately.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		<-sigCh
		close(stopCh)
		if oneShot {
			cancelRoot()
			runs.cancelAll()
			return
		}
		<-sigCh
		cancelRoot()
		runs.cancelAll()
	}()

	st, err := store.Open(rootCtx, store.Config{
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

	opts := sessionOptions{
		workspace:       workspace,
		promptPath:      *promptPath,
		agentsDir:       *agentsDir,
		maxTurns:        *maxTurns,
		fuseSocket:      *fuseSocket,
		projectRoster:   projectRoster,
		cfg:             cfg,
		providersConfig: providerConfig,
		registry:        registry,
		mcpConfig:       mcpConfig,
		store:           st,
		console:         console,
		logger:          logger,
		workerID:        worker,
	}

	if oneShot {
		claimed, err := st.ClaimSession(rootCtx, *sessionID, worker)
		if err != nil {
			// @TODO remove: POC fail-closed; target is graceful degradation.
			console.Error(err.Error())
			console.TurnEnd("failed")
			return 1
		}
		if !claimed {
			stderr("session %s is not pending.\n", *sessionID)
			return 0
		}
		ctx, cancel := context.WithCancel(rootCtx)
		defer cancel()
		removeRun := runs.add(cancel)
		defer removeRun()
		return runSession(ctx, cancel, *sessionID, opts)
	}

	return workerLoop(rootCtx, stopCh, st.ListenWake(rootCtx), opts, *maxConcurrency, runs)
}

// runTracker keeps the cancel functions of in-flight sessions so the signal
// handler can cancel them on shutdown.
type runTracker struct {
	mu      sync.Mutex
	next    uint64
	cancels map[uint64]context.CancelFunc
}

func newRunTracker() *runTracker {
	return &runTracker{cancels: make(map[uint64]context.CancelFunc)}
}

// add registers cancel and returns a function that unregisters it.
func (t *runTracker) add(cancel context.CancelFunc) func() {
	t.mu.Lock()
	id := t.next
	t.next++
	t.cancels[id] = cancel
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		delete(t.cancels, id)
		t.mu.Unlock()
	}
}

func (t *runTracker) cancelAll() {
	t.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(t.cancels))
	for _, cancel := range t.cancels {
		cancels = append(cancels, cancel)
	}
	t.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// openTelemetry builds the wc-log logger. It returns (nil, nil) when no OTLP
// endpoint is configured, which is the normal state for a run without a
// collector.
func openTelemetry(cfg config.Config) (*wclog.Logger, error) {
	if cfg.OTelEndpoint == "" {
		return nil, nil
	}
	return wclog.New(wclog.LoggerConfig{
		ServiceName: "wc-harness",
		Endpoint:    cfg.OTelEndpoint,
		LogDir:      cfg.LogDir,
	})
}

// workerLoop claims sessions until the pod is asked to stop. It runs up to
// maxConcurrency sessions at once so a parent waiting in the task tool does not
// block its own pod from claiming the child session.
func workerLoop(ctx context.Context, stopCh <-chan struct{}, wake <-chan struct{}, opts sessionOptions, maxConcurrency int, runs *runTracker) int {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	sem := make(chan struct{}, maxConcurrency)
	done := make(chan struct{}, 1)
	notifyDone := func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	var wg sync.WaitGroup
	stop := func() int {
		wg.Wait()
		return 0
	}

	delay := time.Second
	wait := func() (bool, bool) {
		waitFor := delay + time.Duration(rand.Int64N(int64(time.Second)))
		if waitFor > 5*time.Second {
			waitFor = 5 * time.Second
		}
		timer := time.NewTimer(waitFor)
		defer func() {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}()
		select {
		case <-stopCh:
			return false, false
		case <-ctx.Done():
			return false, false
		case <-wake:
			return true, true
		case <-done:
			return true, true
		case <-timer.C:
			return false, true
		}
	}

	for {
		select {
		case <-stopCh:
			return stop()
		case <-ctx.Done():
			return stop()
		default:
		}

		if err := opts.store.ReapExpired(ctx); err != nil {
			opts.console.Error(err.Error())
		}

		select {
		case sem <- struct{}{}:
		default:
			// All slots are busy; wait for a run to finish before claiming more.
			if keep, _ := wait(); !keep {
				return stop()
			}
			continue
		}

		id, ok, err := opts.store.ClaimNext(ctx, opts.workerID)
		if err != nil {
			opts.console.Error(err.Error())
			ok = false
		}
		if ok {
			delay = time.Second
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				defer func() {
					<-sem
					notifyDone()
				}()
				runCtx, cancel := context.WithCancel(ctx)
				removeRun := runs.add(cancel)
				defer removeRun()
				code := runSession(runCtx, cancel, id, opts)
				cancel()
				if code != 0 {
					stderr("wc-harness: session %s exited with %d\n", id, code)
				}
			}(id)
			continue
		}
		<-sem

		woken, alive := wait()
		if !alive {
			return stop()
		}
		if woken {
			delay = time.Second
		} else if delay < 5*time.Second {
			delay *= 2
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
		}
	}
}

// runSession runs one already-claimed session. cancel is the run's cancel
// function; the heartbeat calls it when another worker reclaims the lease.
func runSession(ctx context.Context, cancel context.CancelFunc, session string, o sessionOptions) int {
	dbEmitter := store.NewEmitter(context.WithoutCancel(ctx), o.store, session)
	emitter := events.Multi(o.console, dbEmitter)

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go heartbeat(heartbeatCtx, o.store, session, o.workerID, cancel)

	modelName, err := o.store.SessionModel(ctx, session)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("read session model: %w", err))
	}
	selection, err := o.providersConfig.Resolve(modelName)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("resolve model: %w", err))
	}
	reasoningEffort, err := o.store.SessionReasoningEffort(ctx, session)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("read session reasoning effort: %w", err))
	}
	emitter.SessionStart(session, selection.ID)

	absWorkspace, err := filepath.Abs(o.workspace)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("resolve workspace: %w", err))
	}

	agentName, err := o.store.SessionAgent(ctx, session)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("read session agent: %w", err))
	}
	source, err := o.store.SessionSource(ctx, session)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("read session source: %w", err))
	}
	dbEmitter.SetAgent(agentName)
	systemPrompt, err := agent.LoadAgentPrompt(o.agentsDir, agentName)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, err)
	}

	projectName, err := o.store.SessionProject(ctx, session)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("read session project: %w", err))
	}
	var projectRoot string
	if o.projectRoster != nil {
		projectRoot, err = o.projectRoster.Resolve(projectName)
		if err != nil {
			return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("resolve project %q: %w", projectName, err))
		}
	}

	messages, err := conversation(ctx, o.store, session, o.promptPath)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, err)
	}

	if o.fuseSocket != "" {
		if projectRoot == "" {
			return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("project %q has no configured root", projectName))
		}
		fuse := client.New(o.fuseSocket, o.logger)
		mountPoint, err := fuse.Mount(session, projectRoot, agentName)
		if err != nil {
			return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("mount workspace: %w", err))
		}
		defer func() {
			if err := fuse.Unmount(session, projectRoot); err != nil {
				stderr("wc-harness: unmount workspace: %v\n", err)
			}
		}()
		absWorkspace = mountPoint
		stderr("==> fuse mount=%s project=%s session=%s\n", mountPoint, projectRoot, session)
	}

	systemPrompt, err = agent.RenderSystemPrompt(systemPrompt, absWorkspace)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, err)
	}

	registry := o.registry
	planTools, err := tools.New(registry, plan.Tools(plan.Config{
		SessionID: session,
		Store:     o.store,
	})...)
	if err != nil {
		return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("register plan tools: %w", err))
	}
	registry = planTools
	if source == "manual" {
		taskTool := task.Tool(task.Config{
			ParentSessionID: session,
			AgentsDir:       o.agentsDir,
			Store:           o.store,
			CallEventID:     dbEmitter.CallEventID,
		})
		merged, err := tools.New(registry, taskTool)
		if err != nil {
			return fail(emitter, o.store, session, o.workerID, "failed", 1, fmt.Errorf("register task tool: %w", err))
		}
		registry = merged
	}
	if o.mcpConfig != nil && len(o.mcpConfig.Servers) > 0 {
		report := func(result mcp.Report) {
			recordCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			status := store.MCPStatus{
				Server:     result.Server.Name,
				URL:        result.Server.URL,
				Transport:  result.Server.Transport,
				Connected:  result.Connected,
				ToolCount:  result.ToolCount,
				Tools:      result.Tools,
				DurationMS: result.Duration.Milliseconds(),
				Err:        result.Err,
			}
			if err := o.store.RecordMCP(recordCtx, session, status); err != nil {
				stderr("wc-harness: record mcp status: %v\n", err)
			}
		}
		mcpTools, closer, err := mcp.Discover(ctx, o.mcpConfig, o.registry, o.logger, session, report)
		if err != nil {
			_ = fail(emitter, o.store, session, o.workerID, "failed", 1, err)
			panic(fmt.Sprintf("wc-harness: mcp load failed: %v", err))
		}
		defer func() { _ = closer.Close() }()
		if len(mcpTools) > 0 {
			merged, err := tools.New(registry, mcpTools...)
			if err != nil {
				return fail(emitter, o.store, session, o.workerID, "failed", 1, err)
			}
			registry = merged
			stderr("==> session=%s mcp_tools=%d\n", session, len(mcpTools))
		}
	}

	stderr("==> session=%s agent=%s source=%s model=%s workspace=%s tools=%d\n", session, agentName, source, selection.ID, absWorkspace, registry.Len())

	runner := &agent.Agent{
		Client: &llm.Client{
			BaseURL:         selection.BaseURL,
			APIKey:          selection.APIKey,
			Model:           selection.Model,
			ReasoningEffort: reasoningEffort,
		},
		Tools:        registry,
		Workspace:    absWorkspace,
		SystemPrompt: systemPrompt,
		MaxTurns:     o.maxTurns,
		Out:          os.Stdout,
		Log:          os.Stderr,
		Events:       emitter,
		Logger:       o.logger,
		SessionID:    session,
		Model:        selection.Model,
	}
	if err := runner.Run(ctx, messages); err != nil {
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
		return fail(emitter, o.store, session, o.workerID, reason, code, err)
	}

	emitter.TurnEnd("answer")
	if err := dbEmitter.Err(); err != nil {
		// @TODO remove: POC fail-closed; target is log-and-continue.
		stderr("wc-harness: persist events: %v\n", err)
		_ = finishTurn(o.store, session, o.workerID, "failed")
		return 1
	}
	if err := finishTurn(o.store, session, o.workerID, "answer"); err != nil {
		stderr("wc-harness: finish turn: %v\n", err)
		return 1
	}
	return 0
}

// conversation rebuilds the model input for a session. It prefers the stored
// chat history and falls back to the prompt file for the legacy one-shot path.
func conversation(ctx context.Context, st *store.Store, session, promptPath string) ([]llm.Message, error) {
	history, err := st.LoadConversation(ctx, session)
	if err != nil {
		return nil, err
	}
	messages := make([]llm.Message, 0, len(history))
	for _, message := range history {
		messages = append(messages, llm.Message{Role: message.Role, Content: message.Content})
	}
	if len(messages) > 0 {
		return messages, nil
	}

	promptData, err := os.ReadFile(promptPath)
	if err != nil {
		return nil, fmt.Errorf("read prompt: %w", err)
	}
	prompt := strings.TrimSpace(string(promptData))
	if prompt == "" {
		return nil, fmt.Errorf("prompt %s is empty", promptPath)
	}
	return []llm.Message{{Role: "user", Content: prompt}}, nil
}

// heartbeat extends the lease every 30s (lease: 90s).
func heartbeat(ctx context.Context, st *store.Store, session, worker string, cancel context.CancelFunc) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := st.Heartbeat(ctx, session, worker)
			if err != nil {
				stderr("wc-harness: heartbeat %s: %v\n", session, err)
				continue
			}
			if !ok {
				stderr("wc-harness: lost lease on %s\n", session)
				cancel()
				return
			}
		}
	}
}

// workerID resolves the pod identity. Session identity always comes from the DB.
func workerID() string {
	id := os.Getenv("POD_NAME")
	if id == "" {
		id, _ = os.Hostname()
	}
	return sanitizeWorkerID(id)
}

// sanitizeWorkerID matches sessions_worker_id_check: lowercase DNS-like label.
func sanitizeWorkerID(id string) string {
	id = strings.ToLower(id)
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	id = strings.Trim(b.String(), "-")
	if len(id) > 63 {
		id = strings.TrimRight(id[:63], "-")
	}
	if id == "" {
		return "wc-harness"
	}
	return id
}

// fail reports the error, emits the terminal event, and rolls the session up.
func fail(emitter events.Emitter, st *store.Store, session, worker, reason string, code int, err error) int {
	emitter.Error(err.Error())
	emitter.TurnEnd(reason)
	if finishErr := finishTurn(st, session, worker, reason); finishErr != nil {
		stderr("wc-harness: finish turn: %v\n", finishErr)
	}
	return code
}

// finishTurn uses a fresh timeout so shutdown is not blocked by the run context.
func finishTurn(st *store.Store, session, worker, reason string) error {
	if st == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return st.FinishTurn(ctx, session, worker, reason)
}
