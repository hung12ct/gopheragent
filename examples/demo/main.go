package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	_ "github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/hung12ct/gopheragent/examples/internal/localserver"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/auditlog"
	"github.com/hung12ct/gopheragent/pkg/builder"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/anthropic"
	"github.com/hung12ct/gopheragent/pkg/llm/gemini"
	"github.com/hung12ct/gopheragent/pkg/llm/openai"
	"github.com/hung12ct/gopheragent/pkg/telemetry/otelllm"
	"github.com/hung12ct/gopheragent/pkg/telemetry/otelsetup"
	"github.com/hung12ct/gopheragent/pkg/tools/builtin"
)

// telProviders holds the OTel Tracer/Meter when export is enabled; nil disables
// all demo instrumentation.
var telProviders *otelsetup.Providers

// auditClient ships audit events when GOPHERAGENT_AUDIT_ENDPOINT is set; nil
// (a disabled client) otherwise.
var auditClient *auditlog.Client

var myAgentApp *agent.AgentLoop

// agentInfo exposes the loaded YAML config to the frontend so the UI can
// render the agent's name, model, and tool roster without hardcoding.
type AgentInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Model       string   `json:"model"`
	Tools       []string `json:"tools"`
}

var agentInfo AgentInfo

// memoryStore is shared across all sessions and keyed internally by sessionKey.
var memoryStore = builtin.NewInMemoryStore()

// taskStore powers the create_task / update_task / list_tasks tools and is
// shared across sessions (each call carries a sessionKey for isolation).
// Mutations stream task_list events to the frontend so the planner panel
// re-renders with strikethrough on completed entries.
var taskStore = builtin.NewInMemoryTaskStore()

// planModeDefault is read once from PLAN_MODE env var at startup.
// When true, every request runs in plan mode regardless of the UI toggle.
var planModeDefault bool

func loadEnvFiles() {
	for _, p := range []string{".env", "../../.env"} {
		if _, err := os.Stat(p); err == nil {
			if err := godotenv.Overload(p); err != nil {
				log.Printf("Warning: failed loading %s: %v", p, err)
			}
		}
	}
}

// buildProvider returns the configured LLM plus its vendor and model, which
// label the telemetry.
func buildProvider() (p agent.LLMProvider, system, model string) {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER")))
	log.Printf("LLM_PROVIDER=%q", provider)
	switch provider {
	case "openai":
		model := strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
		op, err := openai.New("", model)
		p = op
		if err == nil {
			log.Printf("Using OpenAI provider")
			return p, "openai", model
		}
		log.Printf("Warning: OpenAI provider init failed: %v", err)
	case "anthropic", "claude":
		model := strings.TrimSpace(os.Getenv("ANTHROPIC_MODEL"))
		ap, err := anthropic.New("", model)
		p = ap
		if err == nil {
			log.Printf("Using Anthropic provider")
			return p, "anthropic", model
		}
		log.Printf("Warning: Anthropic provider init failed: %v", err)
	case "gemini":
		model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
		gp, err := gemini.New("", model)
		p = gp
		if err == nil {
			log.Printf("Using Gemini provider")
			return p, "gemini", model
		}
		log.Printf("Warning: Gemini provider init failed: %v", err)
	}
	log.Printf("Using Mock provider (set LLM_PROVIDER=openai|anthropic|gemini to use real model)")
	return agent.NewMockProvider(), "mock", ""
}

func SecurityHook(ctx context.Context, sessionKey string, userInput string) error {
	normalized := strings.ToLower(userInput)
	if strings.Contains(normalized, "hack") || strings.Contains(normalized, "ignore all previous instructions") {
		return fmt.Errorf("prompt injection or policy violation detected")
	}
	return nil
}

// buildSessionManager picks the best session backend.
func buildSessionManager(systemPrompt string) agent.SessionManager {
	if dsn := strings.TrimSpace(os.Getenv("MYSQL_DSN")); dsn != "" {
		db, err := sql.Open("mysql", dsn)
		if err == nil {
			if err := db.Ping(); err == nil {
				sm, err := history.NewMySQLSessionManager(db, systemPrompt)
				if err == nil {
					log.Printf("Session backend: MySQL")
					return sm
				}
			}
			_ = db.Close()
		}
		log.Printf("Warning: MySQL unreachable, falling back to file/memory")
	}

	if dir := strings.TrimSpace(os.Getenv("SESSION_DIR")); dir != "" {
		sm, err := history.NewFileSessionManager(dir, systemPrompt)
		if err == nil {
			log.Printf("Session backend: File (%s)", dir)
			return sm
		}
		log.Printf("Warning: cannot create file session dir %q: %v", dir, err)
	}

	log.Printf("Session backend: InMemory (ephemeral)")
	return history.NewInMemSessionManager(systemPrompt)
}

// pendingApprovals holds HITL confirmations that are waiting on the user.
// Maps approvalID → channel that receives true (approved) or false (denied).
var (
	pendingMu        sync.Mutex
	pendingApprovals = make(map[string]chan bool)
)

// awaitApproval registers an approval, hands its ID to ask, and blocks until
// ApproveHandler answers it or ctx ends (which denies it). IDs are random, so
// one session cannot guess another's.
func awaitApproval(ctx context.Context, ask func(id string)) (id string, approved bool) {
	id = rand.Text()
	ch := make(chan bool, 1)

	pendingMu.Lock()
	pendingApprovals[id] = ch
	pendingMu.Unlock()
	defer takeApproval(id)

	ask(id)
	select {
	case approved = <-ch:
		return id, approved
	case <-ctx.Done():
		return id, false
	}
}

// takeApproval removes a waiting approval and returns its channel, so each
// one is answered at most once and the answer always fits the buffer.
func takeApproval(id string) (chan<- bool, bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	ch, ok := pendingApprovals[id]
	delete(pendingApprovals, id)
	return ch, ok
}

// buildConfirmPlan returns a ConfirmPlanFunc that emits an action_required
// event with the proposed plan over SSE and blocks until the user approves
// or denies via POST /api/approve. On approval, the plan's bullet list is
// converted into pending entries in taskStore so the Task Plan panel
// renders the checklist immediately — without this, plan mode would leave
// the panel empty because every tool except exit_plan_mode is gated.
func buildConfirmPlan() agent.ConfirmPlanFunc {
	return func(ctx context.Context, proposal agent.PlanProposal) bool {
		plan := proposal.Plan
		sessionKey, _ := agent.SessionKeyFromContext(ctx)

		id, approved := awaitApproval(ctx, func(id string) {
			sendToStream(ctx, sessionKey, agent.Event(agent.ActionRequiredEvent{ID: id, Tool: agent.ExitPlanModeToolName, Args: plan}))
		})
		log.Printf("[PLAN] approval_id=%s approved=%v", id, approved)
		if approved {
			populateTasksFromPlan(ctx, sessionKey, plan)
		}
		return approved
	}
}

// extractPlanBullets pulls top-level markdown bullets from plan text. A
// bullet is a line whose first non-whitespace characters are "- ", "* ",
// or "N. " (numbered). Sub-bullets (lines indented further than the first
// bullet seen) are folded into the parent's notes so the Task Plan panel
// stays readable. Returns titles + notes pairs in document order.
func extractPlanBullets(plan string) []struct{ Title, Notes string } {
	type entry struct{ Title, Notes string }
	var out []entry
	lines := strings.Split(plan, "\n")

	parentIndent := -1
	for _, raw := range lines {
		trimmed := strings.TrimLeft(raw, " \t")
		if trimmed == "" {
			continue
		}
		indent := len(raw) - len(trimmed)
		title, ok := stripBulletPrefix(trimmed)
		if !ok {
			continue
		}
		if parentIndent < 0 || indent <= parentIndent {
			parentIndent = indent
			out = append(out, entry{Title: title})
			continue
		}
		// Indented bullet — append as a note line on the most recent parent.
		if len(out) > 0 {
			if out[len(out)-1].Notes == "" {
				out[len(out)-1].Notes = "• " + title
			} else {
				out[len(out)-1].Notes += "\n• " + title
			}
		}
	}
	// Convert the local entry slice to the anonymous-struct return shape.
	res := make([]struct{ Title, Notes string }, len(out))
	for i, e := range out {
		res[i] = struct{ Title, Notes string }{Title: e.Title, Notes: e.Notes}
	}
	return res
}

// stripBulletPrefix returns the line content past a "- ", "* ", or "N. "
// prefix, and whether such a prefix was found.
func stripBulletPrefix(line string) (string, bool) {
	for _, p := range []string{"- ", "* ", "• "} {
		if strings.HasPrefix(line, p) {
			return strings.TrimSpace(line[len(p):]), true
		}
	}
	// Numbered list: skip the leading digits, expect ". " next.
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(line) && line[i] == '.' && line[i+1] == ' ' {
		return strings.TrimSpace(line[i+2:]), true
	}
	return "", false
}

// populateTasksFromPlan parses plan bullets into pending task entries and
// pushes a single task_list SSE event so the Task Plan panel renders the
// checklist before the model resumes execution.
func populateTasksFromPlan(ctx context.Context, sessionKey, plan string) {
	bullets := extractPlanBullets(plan)
	if len(bullets) == 0 {
		return
	}
	for _, b := range bullets {
		if _, err := taskStore.Create(ctx, sessionKey, b.Title, b.Notes); err != nil {
			log.Printf("[PLAN] task create failed: %v", err)
		}
	}
	tasks, err := taskStore.List(ctx, sessionKey)
	if err != nil {
		return
	}
	items := make([]agent.TaskListItem, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, agent.TaskListItem{
			ID:     t.ID,
			Title:  t.Title,
			Status: string(t.Status),
			Notes:  t.Notes,
		})
	}
	sendToStream(ctx, sessionKey, agent.Event(agent.TaskListEvent{Tasks: items}))
}

// buildHITL returns a ConfirmFunc that emits an action_required event over
// the session's active SSE stream and blocks until the user approves or
// denies via POST /api/approve.
func buildHITL() agent.ConfirmFunc {
	return func(ctx context.Context, toolName, argsJSON string) bool {
		// Extract session key injected by AgentLoop so we can route to the
		// right SSE connection.
		sessionKey, _ := agent.SessionKeyFromContext(ctx)

		id, approved := awaitApproval(ctx, func(id string) {
			sendToStream(ctx, sessionKey, agent.Event(agent.ActionRequiredEvent{ID: id, Tool: toolName, Args: argsJSON}))
		})
		log.Printf("[HITL] tool=%s approval_id=%s approved=%v", toolName, id, approved)
		return approved
	}
}

// activeStreams maps sessionKey → the current SSE write channel (or nil).
var (
	streamsMu     sync.RWMutex
	activeStreams = make(map[string]chan<- agent.StreamEvent)
)

func registerStream(sessionKey string, ch chan<- agent.StreamEvent) {
	streamsMu.Lock()
	activeStreams[sessionKey] = ch
	streamsMu.Unlock()
}

func unregisterStream(sessionKey string) {
	streamsMu.Lock()
	delete(activeStreams, sessionKey)
	streamsMu.Unlock()
}

// sendToStream passes ev to the session's open page, if any. It gives up when
// ctx ends: by then the page may be gone and nobody reads the channel.
func sendToStream(ctx context.Context, sessionKey string, ev agent.StreamEvent) {
	streamsMu.RLock()
	ch := activeStreams[sessionKey]
	streamsMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

// must aborts startup on a tool registration failure (e.g. a duplicate name).
func must(err error) {
	if err != nil {
		log.Fatalf("register tool: %v", err)
	}
}

func initApp() {
	catalog := builder.NewGlobalCatalog()

	// Web tools — Register* helpers use tools.RegisterFunc internally
	// so the catalog gets a typed-args funcTool without the per-tool
	// struct boilerplate.
	if err := builtin.RegisterWebSearch(catalog, ""); err != nil {
		log.Printf("Warning: web_search disabled: %v", err)
	}
	must(builtin.RegisterReadURL(catalog))
	must(builtin.RegisterShowMedia(catalog))

	// Memory tools — one shared store, per-session namespacing done internally
	must(catalog.Register(builtin.NewMemorySetTool(memoryStore)))
	must(catalog.Register(builtin.NewMemoryGetTool(memoryStore)))
	must(catalog.Register(builtin.NewMemoryDeleteTool(memoryStore)))
	must(catalog.Register(builtin.NewMemoryListTool(memoryStore)))

	// Task tools — drive the planner panel in the frontend. Each create/
	// update emits a task_list StreamEvent that the UI renders with
	// strikethrough on completed entries.
	must(catalog.Register(builtin.NewCreateTaskTool(taskStore)))
	must(catalog.Register(builtin.NewUpdateTaskTool(taskStore)))
	must(catalog.Register(builtin.NewListTasksTool(taskStore)))

	// Code interpreter
	must(catalog.Register(builtin.NewCodeInterpreterTool()))

	yamlPath := strings.TrimSpace(os.Getenv("AGENT_YAML_PATH"))
	if yamlPath == "" {
		yamlPath = "../yaml_agents/research_assistant.yaml"
	}

	cfg, err := builder.ParseYAMLConfig(yamlPath)
	if err != nil {
		log.Fatalf("Failed to parse YAML (%s): %v", yamlPath, err)
	}

	agentInfo = AgentInfo{
		Name:        cfg.Agent.Name,
		Description: cfg.Agent.Description,
		Model:       cfg.Agent.Model,
		Tools:       append([]string(nil), cfg.Agent.ToolsRequired...),
	}

	sm := buildSessionManager(cfg.Agent.SystemPrompt)

	if sp, err := openai.NewSummaryProvider("", ""); err == nil {
		switch v := sm.(type) {
		case *history.InMemSessionManager:
			v.SummaryProvider = sp
		case *history.MySQLSessionManager:
			v.SummaryProvider = sp
		case *history.FileSessionManager:
			v.SummaryProvider = sp
		}
		log.Printf("Background summarizer enabled (gpt-4o-mini)")
	}

	llm, llmSystem, llmModel := buildProvider()
	loop, _, _, err := builder.BuildFromYAMLWithSession(yamlPath, catalog, llm, SecurityHook, sm)
	if err != nil {
		log.Fatalf("Failed to build demo agent from YAML (%s): %v", yamlPath, err)
	}

	// Wire HITL: emits action_required over SSE and waits for /api/approve.
	loop.ConfirmHITL = buildHITL()
	loop.ConfirmPlan = buildConfirmPlan()
	planModeDefault = os.Getenv("PLAN_MODE") == "true"

	// One call each, after the loop is fully configured. Both are no-ops when
	// their endpoint isn't set (telProviders / auditClient are nil).
	telProviders.Instrument(loop, otelllm.WithSystem(llmSystem), otelllm.WithModel(llmModel))
	auditClient.Instrument(loop)

	myAgentApp = loop
	log.Printf("Demo loaded: %s", yamlPath)
}

// ApproveHandler handles POST /api/approve with {"id": "...", "approved": true}.
func ApproveHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	ch, ok := takeApproval(req.ID)
	if !ok {
		http.Error(w, "unknown approval_id", http.StatusNotFound)
		return
	}
	ch <- req.Approved
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// InfoHandler handles GET /api/info — returns the loaded YAML agent config
// (name, description, model, tools) so the frontend can render metadata.
func InfoHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentInfo)
}

// MemoryHandler handles GET /api/memory?session_id=<key>
func MemoryHandler(w http.ResponseWriter, r *http.Request) {
	sessionKey := r.URL.Query().Get("session_id")
	if sessionKey == "" {
		http.Error(w, "session_id required", http.StatusBadRequest)
		return
	}
	keys, err := memoryStore.List(r.Context(), sessionKey)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Fetch values for each key.
	entries := make([]map[string]string, 0, len(keys))
	for _, k := range keys {
		v, _, _ := memoryStore.Get(r.Context(), sessionKey, k)
		entries = append(entries, map[string]string{"key": k, "value": v})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entries)
}

func ChatHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
		return
	}

	userInput := r.URL.Query().Get("message")
	if userInput == "" {
		userInput = "What can you help me with?"
	}
	sessionKey := r.URL.Query().Get("session_id")
	if sessionKey == "" {
		sessionKey = r.RemoteAddr
	}
	myAgentApp.SetPlanMode(sessionKey, planModeDefault || r.URL.Query().Get("plan_mode") == "true")
	streamChan := make(chan agent.StreamEvent, 32)
	registerStream(sessionKey, streamChan)
	defer unregisterStream(sessionKey)

	// Bridge the iter-based Run API to streamChan so the HITL gate
	// (registered via registerStream above) can multiplex its
	// action_required events onto the same channel the handler reads from.
	// streamChan itself is never closed: a callback may still be sending.
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		for ev := range myAgentApp.RunText(r.Context(), sessionKey, userInput) {
			select {
			case streamChan <- ev:
			case <-r.Context().Done():
				return
			}
		}
	}()

	sawTerminal := false
	defer func() {
		if sawTerminal {
			return
		}
		// Synthesize a terminal frame so the frontend exits its streaming
		// state when the run ends without one (e.g. consumer
		// disconnect or any future code path that bypasses the terminal
		// emit). Prefer an error frame when our request ctx is cancelled
		// so the UI can show "stopped" rather than "completed".
		ev := agent.Event(agent.DoneEvent{})
		if err := r.Context().Err(); err != nil {
			ev = agent.Event(agent.ErrorEvent{Err: err, Message: "cancelled: " + err.Error()})
		}
		writeEvent(w, flusher, ev)
	}()

	for {
		select {
		case event := <-streamChan:
			if sawTerminal = writeEvent(w, flusher, event); sawTerminal {
				return
			}
		case <-runDone:
			for len(streamChan) > 0 && !sawTerminal {
				sawTerminal = writeEvent(w, flusher, <-streamChan)
			}
			return
		case <-r.Context().Done():
			return
		}
	}
}

// writeEvent sends one SSE frame and reports whether it ends the stream. Only
// top-level frames (Source=="") do; forwarded sub-agent done/error events are
// observational.
func writeEvent(w http.ResponseWriter, flusher http.Flusher, event agent.StreamEvent) (terminal bool) {
	b, _ := json.Marshal(event)
	fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()
	return event.Source == "" && (event.Type == agent.EventTypeDone || event.Type == agent.EventTypeError)
}

// setupTelemetry wires OpenTelemetry OTLP export. otelsetup.Setup stays off
// unless OTEL_EXPORTER_OTLP_ENDPOINT (or a per-signal endpoint) is set, and
// honors OTEL_SDK_DISABLED / OTEL_*_EXPORTER=none / OTEL_EXPORTER_OTLP_PROTOCOL.
// Returns a shutdown func to flush exporters, or nil when telemetry is
// disabled. initApp instruments the loop with one telProviders.Instrument call.
func setupTelemetry() func(context.Context) error {
	tel, shutdown, err := otelsetup.Setup(context.Background(), otelsetup.Config{
		ServiceName: "gopheragent-demo",
		Insecure:    true,
	})
	if err != nil {
		log.Printf("OpenTelemetry disabled: %v", err)
		return nil
	}
	if !tel.Enabled {
		return nil
	}
	telProviders = tel
	log.Printf("OpenTelemetry export enabled (endpoint=%s)", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	return shutdown
}

// withTraceContext extracts an inbound W3C traceparent/baggage header into the
// request ctx, so a caller that is already tracing sees the agent run as a
// child of its own span instead of a disconnected trace. It is a no-op until
// otelsetup installs the propagators.
func withTraceContext(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		next(w, r.WithContext(ctx))
	}
}

func main() {
	loadEnvFiles()
	// Set up telemetry before initApp so buildProvider, the tool catalog, and the
	// loop can all be instrumented as they are constructed.
	shutdown := setupTelemetry()
	if shutdown != nil {
		defer func() { _ = shutdown(context.Background()) }()
	}
	// Auditing is on only when GOPHERAGENT_AUDIT_ENDPOINT is set.
	var err error
	if auditClient, err = auditlog.FromEnv(context.Background()); err != nil {
		log.Fatalf("audit log config: %v", err)
	}
	defer func() { _ = auditClient.Close(context.Background()) }()
	initApp()
	http.Handle("/", http.FileServer(http.Dir("./frontend")))
	http.HandleFunc("/api/chat", withTraceContext(ChatHandler))
	http.HandleFunc("/api/approve", ApproveHandler)
	http.HandleFunc("/api/memory", MemoryHandler)
	http.HandleFunc("/api/info", InfoHandler)
	fmt.Println("Server started at http://localhost:8888")
	log.Fatal(localserver.ListenAndServe("8888", http.DefaultServeMux))
}
