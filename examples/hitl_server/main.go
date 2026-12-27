// Package main is a reference HITL (Human-In-The-Loop) server built on
// GopherAgent. It bridges the synchronous ConfirmHITL callback with an async
// HTTP approval workflow so a web client can approve / deny risky tool calls
// in real time.
//
// The flow:
//
//  1. Client POSTs a prompt to /chat. The server starts an AgentLoop and
//     streams StreamEvents back as SSE.
//  2. When the agent wants to call a tool that declares
//     RequiresConfirmation() == true, the loop invokes the ConfirmHITL hook.
//     The server enqueues a pending approval (keyed by a generated ID),
//     emits an "action_required" SSE event containing that ID, and blocks
//     the tool call until a decision arrives.
//  3. The client inspects the pending call and POSTs a decision to
//     /approve with {"id": "...", "approved": true|false}. The server
//     delivers the boolean to the waiting hook and the agent resumes.
//
// This is a single-process reference — the pending map lives in memory, so
// restarting the server cancels in-flight approvals. There is no login either:
// the server answers this machine only and refuses requests from other web
// pages, so add authentication before exposing it. For production, persist
// pending approvals to a store that survives restarts and fan them out to
// every replica (Redis pub/sub, a DB row with a TTL, etc.).
//
// Run:
//
//	OPENAI_API_KEY=sk-... go run ./examples/hitl_server
//
// Demo with curl (two terminals):
//
//	# terminal 1 — start the chat
//	curl -N -X POST http://localhost:8080/chat \
//	  -H "Content-Type: application/json" \
//	  -d '{"session_id":"demo","message":"Delete /tmp/foo using the shell tool."}'
//
//	# watch for: event: action_required
//	#            data: {"type":"action_required","payload":{"id":"...","tool":"shell","args":"..."}}
//
//	# terminal 2 — approve the call
//	curl -X POST http://localhost:8080/approve \
//	  -H "Content-Type: application/json" \
//	  -d '{"id":"...","approved":true}'
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"

	"github.com/hung12ct/gopheragent/examples/internal/localserver"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/openai"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// ── Approval broker ─────────────────────────────────────────────────────────

// pendingApproval is a tool call waiting for a human decision.
type pendingApproval struct {
	Tool     string
	Args     string
	decision chan bool
}

// approvalBroker is the bridge between the sync ConfirmFunc signature and the
// async /approve HTTP endpoint. Callers of Await block until Decide is called
// for the same ID (or the context is cancelled).
type approvalBroker struct {
	mu      sync.Mutex
	pending map[string]*pendingApproval
}

func newApprovalBroker() *approvalBroker {
	return &approvalBroker{pending: make(map[string]*pendingApproval)}
}

// Await registers a new pending approval and blocks until Decide delivers a
// verdict or ctx is cancelled (in which case the call is auto-denied).
// Returns the generated ID alongside the decision channel so the caller can
// surface the ID to the human before blocking.
func (b *approvalBroker) Await(ctx context.Context, tool, args string, onEnqueue func(id string)) bool {
	id := rand.Text()
	p := &pendingApproval{Tool: tool, Args: args, decision: make(chan bool, 1)}

	b.mu.Lock()
	b.pending[id] = p
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}()

	if onEnqueue != nil {
		onEnqueue(id)
	}

	select {
	case verdict := <-p.decision:
		return verdict
	case <-ctx.Done():
		return false
	}
}

// Decide delivers a verdict for a pending approval. Returns an error if the
// ID is unknown (typically because it timed out or the agent was cancelled).
func (b *approvalBroker) Decide(id string, approved bool) error {
	b.mu.Lock()
	p, ok := b.pending[id]
	b.mu.Unlock()
	if !ok {
		return errors.New("unknown or expired approval id")
	}
	select {
	case p.decision <- approved:
		return nil
	default:
		return errors.New("approval already decided")
	}
}

// ── Demo tool ───────────────────────────────────────────────────────────────

// shellTool is a fake risky tool that always requires confirmation. It does
// not actually run a shell — the point is to exercise the HITL flow.
type shellTool struct{}

func (shellTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{
		Name:        "shell",
		Description: "Execute a shell command (simulation).",
		Parameters: tools.ToolSchema{
			Type: "object",
			Properties: map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to run.",
				},
			},
			Required: []string{"command"},
		},
		RequiresConfirmation: true,
		Display:              tools.DefaultDisplay("shell", "Execute a shell command (simulation)."),
	}
}

func (shellTool) Execute(_ context.Context, argsJSON string) (tools.Result, error) {
	return tools.Text(fmt.Sprintf("(simulated) executed: %s", argsJSON)), nil
}

// ── Server wiring ───────────────────────────────────────────────────────────

func main() {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		log.Fatal("OPENAI_API_KEY is required")
	}

	provider, err := openai.New(apiKey, "gpt-4o-mini")
	if err != nil {
		log.Fatalf("create provider: %v", err)
	}

	sessions := history.NewInMemSessionManager(
		"You are a helpful assistant. Use the shell tool whenever the user asks you to run a command.",
	)
	registry := tools.NewRegistry()
	if err := registry.Register(shellTool{}); err != nil {
		log.Fatalf("register shell tool: %v", err)
	}

	broker := newApprovalBroker()

	loop := agent.NewAgentLoop(sessions, registry, provider)
	loop.EmitThoughts = true

	streams := &sessionStreams{open: make(map[string]chan<- agent.StreamEvent)}
	loop.ConfirmHITL = confirmOver(broker, streams)

	http.HandleFunc("/chat", chatHandler(loop, streams))
	http.HandleFunc("/approve", approveHandler(broker))
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	log.Printf("gopheragent HITL server on localhost:8080 (POST /chat, POST /approve)")
	log.Fatal(localserver.ListenAndServe("8080", http.DefaultServeMux))
}

// sessionStreams holds the open SSE stream of each session, so ConfirmHITL can
// reach the client that started the chat.
type sessionStreams struct {
	mu   sync.Mutex
	open map[string]chan<- agent.StreamEvent
}

func (s *sessionStreams) set(sessionID string, ch chan<- agent.StreamEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch == nil {
		delete(s.open, sessionID)
		return
	}
	s.open[sessionID] = ch
}

func (s *sessionStreams) send(ctx context.Context, sessionID string, ev agent.StreamEvent) {
	s.mu.Lock()
	ch := s.open[sessionID]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

// confirmOver asks for approval on the stream of the session that made the
// call, and waits for the answer from /approve.
func confirmOver(broker *approvalBroker, streams *sessionStreams) agent.ConfirmFunc {
	return func(ctx context.Context, toolName, argsJSON string) bool {
		sessionID, _ := agent.SessionKeyFromContext(ctx)
		return broker.Await(ctx, toolName, argsJSON, func(id string) {
			streams.send(ctx, sessionID, agent.Event(agent.ActionRequiredEvent{ID: id, Tool: toolName, Args: argsJSON}))
		})
	}
}

func chatHandler(loop *agent.AgentLoop, streams *sessionStreams) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SessionID string `json:"session_id"`
			Message   string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.SessionID == "" || req.Message == "" {
			http.Error(w, "session_id and message are required", http.StatusBadRequest)
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		// The run and ConfirmHITL both feed events; only this handler writes
		// the response. events is never closed: a callback may still send.
		events := make(chan agent.StreamEvent, 64)
		streams.set(req.SessionID, events)
		defer streams.set(req.SessionID, nil)

		ctx := r.Context()
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			for ev := range loop.RunText(ctx, req.SessionID, req.Message) {
				select {
				case events <- ev:
				case <-ctx.Done():
					return
				}
			}
		}()

		for {
			select {
			case ev := <-events:
				writeEvent(w, flusher, ev)
			case <-runDone:
				for len(events) > 0 {
					writeEvent(w, flusher, <-events)
				}
				return
			case <-ctx.Done():
				return
			}
		}
	}
}

func writeEvent(w http.ResponseWriter, flusher http.Flusher, ev agent.StreamEvent) {
	payload, err := json.Marshal(ev)
	if err != nil {
		log.Printf("sse: marshal: %v", err)
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, payload)
	flusher.Flush()
}

func approveHandler(broker *approvalBroker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID       string `json:"id"`
			Approved bool   `json:"approved"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == "" {
			http.Error(w, "id is required", http.StatusBadRequest)
			return
		}
		if err := broker.Decide(req.ID, req.Approved); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}
