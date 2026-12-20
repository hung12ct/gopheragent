package agent

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// ActiveTask is the in-memory handle for a running async task. It is removed
// from AsyncTaskManager.ActiveTasks once the underlying goroutine exits.
type ActiveTask struct {
	// CancelFunc stops the worker goroutine.
	CancelFunc context.CancelFunc
	// InstructionChan delivers steering instructions from the main agent to
	// the worker. Buffered — senders never block, but excess instructions are
	// drained at each iteration boundary.
	InstructionChan chan string

	// sessionKey is the parent session that owns the task. Cancel and update
	// requests from any other session are refused as "not found".
	sessionKey string
	// final is the worker's last record when every attempt to save it
	// failed. Set (under AsyncTaskManager.mu) only after the worker exited;
	// SyncTasks keeps retrying it and reports it meanwhile.
	final *history.AsyncTask
}

// AsyncTaskManager owns the lifecycle of background worker agents. Each task
// runs a separate AgentLoop in its own goroutine with an isolated session key.
// The task metadata (status, result) is persisted under the *parent* session's
// AsyncTasks map, while the worker's message history lives under a dedicated
// per-task session key that is deleted when the worker exits.
//
// When MaxConcurrent is greater than zero, StartTask rejects new tasks beyond
// that cap with an error rather than queueing. This is a backpressure signal —
// the caller decides whether to retry, drop, or surface to the user.
type AsyncTaskManager struct {
	mu          sync.RWMutex
	ActiveTasks map[string]*ActiveTask
	Sessions    SessionManager
	Tools       *tools.Registry
	LLM         LLMProvider

	// MaxConcurrent caps the number of simultaneously running worker
	// goroutines. 0 means unlimited (the default). Set via WithMaxConcurrent.
	MaxConcurrent int
	sem           chan struct{}

	// sessionLocks serializes every read-modify-write of one session's task
	// map. The lock deliberately spans the store I/O, because that I/O is
	// exactly what it serializes. Striped by key hash: fixed memory, no
	// allocation, and unrelated sessions rarely share a stripe. Per process
	// only; it does not guard several processes sharing one store.
	sessionLocks [sessionLockStripes]sync.Mutex
}

const sessionLockStripes = 64

// sessionLock returns the stripe guarding sessionKey's task map (FNV-1a).
func (m *AsyncTaskManager) sessionLock(sessionKey string) *sync.Mutex {
	h := uint32(2166136261)
	for i := 0; i < len(sessionKey); i++ {
		h ^= uint32(sessionKey[i])
		h *= 16777619
	}
	return &m.sessionLocks[h%sessionLockStripes]
}

// NewAsyncTaskManager constructs a manager wired to the given dependencies.
func NewAsyncTaskManager(sessions SessionManager, registry *tools.Registry, llm LLMProvider) *AsyncTaskManager {
	return &AsyncTaskManager{
		ActiveTasks: make(map[string]*ActiveTask),
		Sessions:    sessions,
		Tools:       registry,
		LLM:         llm,
	}
}

// WithMaxConcurrent caps the number of simultaneously running worker
// goroutines at n. StartTask returns an error when the cap is reached.
// n == 0 removes the cap (unlimited). Typically called once right after
// NewAsyncTaskManager; changing the cap while tasks are active is allowed
// but the new cap only applies to subsequent StartTask calls.
func (m *AsyncTaskManager) WithMaxConcurrent(n int) *AsyncTaskManager {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.MaxConcurrent = n
	if n > 0 {
		m.sem = make(chan struct{}, n)
	} else {
		m.sem = nil
	}
	return m
}

// StartTask registers a new async task and launches the worker goroutine.
// Returns the task_id immediately; the worker runs detached from parentCtx so
// it survives the HTTP request that spawned it.
//
// The worker context is built via context.WithoutCancel(parentCtx): it
// inherits every value the caller installed (user_id, request_id, tracer
// spans, dynamic-context func, sub-agent emitter — anything middleware
// stamped onto ctx) but does NOT inherit the parent's Done channel, so the
// SSE connection closing won't kill an in-flight Veo poll. Session writes
// for the task metadata reuse the same WithoutCancel ctx so they keep
// caller-supplied values too while still surviving caller cancellation.
func (m *AsyncTaskManager) StartTask(parentCtx context.Context, sessionKey, agentName, description string) (string, error) {
	// Enforce the concurrency cap. Non-blocking acquire — a full semaphore
	// means the caller asked for more than the cap allows.
	m.mu.RLock()
	sem := m.sem
	cap := m.MaxConcurrent
	m.mu.RUnlock()
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return "", fmt.Errorf("agent: async task cap reached (%d in flight)", cap)
		}
	}

	taskID := fmt.Sprintf("async-%s-%d", agentName, time.Now().UnixNano())

	// detachedCtx keeps every value the caller installed (user_id, tracer
	// spans, dynamic-context func, sub-agent emitter, …) but is immune to
	// parentCtx cancellation. Tools running inside the worker therefore
	// observe the same ctx-stored values they would in a synchronous call,
	// which is exactly what middleware-driven systems expect.
	detachedCtx := context.WithoutCancel(parentCtx)
	workerCtx, cancel := context.WithCancel(detachedCtx)

	task := &ActiveTask{
		CancelFunc:      cancel,
		InstructionChan: make(chan string, 10),
		sessionKey:      sessionKey,
	}
	m.mu.Lock()
	m.ActiveTasks[taskID] = task
	m.mu.Unlock()

	if err := m.recordStart(detachedCtx, sessionKey, taskID, agentName); err != nil {
		m.mu.Lock()
		delete(m.ActiveTasks, taskID)
		m.mu.Unlock()
		cancel()
		if sem != nil {
			<-sem
		}
		return "", err
	}

	go m.runLoop(workerCtx, task, taskID, sessionKey, agentName, description)

	return taskID, nil
}

// recordStart persists the new task as running under the parent session. A
// failed read must not fall back to an empty map: the save would then erase
// the session's other tasks.
func (m *AsyncTaskManager) recordStart(ctx context.Context, sessionKey, taskID, agentName string) error {
	lock := m.sessionLock(sessionKey)
	lock.Lock()
	defer lock.Unlock()
	tasks, err := m.Sessions.AsyncTasks(ctx, sessionKey)
	if err != nil {
		return fmt.Errorf("agent: read async tasks for %q: %w", sessionKey, err)
	}
	if tasks == nil {
		tasks = map[string]history.AsyncTask{}
	}
	tasks[taskID] = history.AsyncTask{
		TaskID:    taskID,
		AgentName: agentName,
		Status:    "running",
	}
	if err := m.Sessions.SaveAsyncTasks(ctx, sessionKey, tasks); err != nil {
		return fmt.Errorf("agent: save async tasks for %q: %w", sessionKey, err)
	}
	return nil
}

// runLoop is the worker goroutine body. It creates a fresh AgentLoop with an
// isolated session and runs until completion, cancellation, or error. The
// worker session is deleted on exit so history does not accumulate.
func (m *AsyncTaskManager) runLoop(ctx context.Context, task *ActiveTask, taskID, sessionKey, agentName, initialDesc string) {
	workerSessionKey := taskID
	defer func() {
		// Release the concurrency slot first so a waiting caller can proceed
		// even if session cleanup is slow.
		m.mu.RLock()
		sem := m.sem
		m.mu.RUnlock()
		if sem != nil {
			<-sem
		}
		// Cleanup ctx must outlive the worker's own cancellation but should
		// keep ctx-stored values (e.g., a session-manager middleware that
		// reads request_id for logging). WithoutCancel does both.
		if err := m.Sessions.Delete(context.WithoutCancel(ctx), workerSessionKey); err != nil {
			log.Printf("[async] worker session cleanup failed for %q: %v", workerSessionKey, err)
		}
	}()

	workerLoop := NewAgentLoop(m.Sessions, m.Tools, m.LLM)
	workerLoop.MaxIters = 20
	workerLoop.EmitThoughts = false
	workerLoop.DynamicContext = DynamicContextFuncFromContext(ctx)

	workerLoop.BeforeHooks = append(workerLoop.BeforeHooks, func(hookCtx context.Context, _ string, _ string) error {
		m.mu.RLock()
		task, ok := m.ActiveTasks[taskID]
		m.mu.RUnlock()
		if !ok {
			return nil
		}
		// Drain all pending instructions so none are lost when multiple
		// updates arrive during a single iteration.
		var collected []string
	drain:
		for {
			select {
			case inst := <-task.InstructionChan:
				collected = append(collected, inst)
			default:
				break drain
			}
		}
		if len(collected) > 0 {
			msgs, herr := m.Sessions.History(hookCtx, workerSessionKey)
			if herr != nil {
				log.Printf("[async] history read failed for worker %q: %v", workerSessionKey, herr)
				return nil
			}
			for _, inst := range collected {
				msgs = append(msgs, history.Message{Role: "user", Content: "[Update from Main Agent]: " + inst})
			}
			if serr := m.Sessions.SaveHistory(hookCtx, workerSessionKey, msgs); serr != nil {
				log.Printf("[async] history save failed for worker %q: %v", workerSessionKey, serr)
			}
		}
		return nil
	})

	instruction := fmt.Sprintf("[%s Async Worker]\nTask: %s", agentName, initialDesc)
	result, err := workerLoop.RunIteration(ctx, workerSessionKey, instruction)

	finalStatus := "success"
	finalResult := result
	if err != nil {
		if ctx.Err() != nil {
			finalStatus = "cancelled"
			finalResult = "Task cancelled by parent."
		} else {
			finalStatus = "error"
			finalResult = err.Error()
		}
	}

	// Final status write needs to land even when the worker's ctx was
	// cancelled mid-run. WithoutCancel keeps the caller-supplied values
	// (user_id etc.) so a value-aware session manager still sees them.
	m.finishTask(context.WithoutCancel(ctx), task, history.AsyncTask{
		TaskID:    taskID,
		AgentName: agentName,
		Status:    finalStatus,
		Result:    finalResult,
	})
}

// finishAttempts bounds the retries of a worker's final record write.
const finishAttempts = 3

// finishTask stores the worker's final record and drops its ActiveTasks
// entry. When every attempt fails, the record stays on the entry so SyncTasks
// reports and retries it instead of calling the task interrupted.
func (m *AsyncTaskManager) finishTask(ctx context.Context, task *ActiveTask, final history.AsyncTask) {
	lock := m.sessionLock(task.sessionKey)
	lock.Lock()
	defer lock.Unlock()

	var err error
	for attempt := range finishAttempts {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
		if _, err = m.Sessions.FinishAsyncTask(ctx, task.sessionKey, final); err == nil {
			break
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.ActiveTasks, final.TaskID)
		return
	}
	log.Printf("[async] final save failed for %q task %q: %v", task.sessionKey, final.TaskID, err)
	task.final = &final
	m.ActiveTasks[final.TaskID] = task
}

// CancelTask signals the worker goroutine to stop and marks the task as
// cancelled in the parent session. Returns an error when taskID is not
// currently active. ctx supplies caller-stamped values (trace IDs, user IDs)
// to the session backend; cancellation is intentionally stripped so the
// final status update survives request-scoped teardown.
func (m *AsyncTaskManager) CancelTask(ctx context.Context, sessionKey, taskID string) error {
	m.mu.Lock()
	task, ok := m.ActiveTasks[taskID]
	ok = ok && task.sessionKey == sessionKey && task.final == nil
	if ok {
		task.CancelFunc()
		delete(m.ActiveTasks, taskID)
	}
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("agent: task %q not found or already completed", taskID)
	}

	persistCtx := context.WithoutCancel(ctx)
	lock := m.sessionLock(sessionKey)
	lock.Lock()
	defer lock.Unlock()
	tasks, err := m.Sessions.AsyncTasks(persistCtx, sessionKey)
	if err != nil {
		log.Printf("[async] read tasks failed for %q: %v", sessionKey, err)
		return nil
	}
	if task, exists := tasks[taskID]; exists {
		task.Status = "cancelled"
		if _, err := m.Sessions.FinishAsyncTask(persistCtx, sessionKey, task); err != nil {
			log.Printf("[async] save failed for %q: %v", sessionKey, err)
		}
	}
	return nil
}

// UpdateTask delivers a steering instruction to a running worker owned by
// sessionKey. It is non-blocking: when the worker's buffer is full the
// instruction is refused with an error rather than dropped silently.
func (m *AsyncTaskManager) UpdateTask(sessionKey, taskID, instruction string) error {
	m.mu.RLock()
	task, ok := m.ActiveTasks[taskID]
	m.mu.RUnlock()
	if ok {
		m.mu.RLock()
		ok = task.sessionKey == sessionKey && task.final == nil
		m.mu.RUnlock()
	}
	if !ok {
		return fmt.Errorf("agent: task %q is not active or not running locally", taskID)
	}
	select {
	case task.InstructionChan <- instruction:
		return nil
	default:
		return fmt.Errorf("agent: task %q instruction queue is full", taskID)
	}
}

// SyncTasks reconciles persisted task metadata with the manager's in-memory
// ActiveTasks map. Tasks whose status says "running" but are not present in
// ActiveTasks are marked "interrupted" (e.g., the process restarted); a
// final record whose save failed earlier is applied and retried. Returns a
// snapshot copy of the reconciled task map. ctx supplies caller values to
// the session backend; cancellation is stripped so reconciliation outlives
// request-scoped teardown.
func (m *AsyncTaskManager) SyncTasks(ctx context.Context, sessionKey string) map[string]history.AsyncTask {
	persistCtx := context.WithoutCancel(ctx)
	lock := m.sessionLock(sessionKey)
	lock.Lock()
	defer lock.Unlock()
	tasks, err := m.Sessions.AsyncTasks(persistCtx, sessionKey)
	if err != nil {
		log.Printf("[async] read tasks failed for %q: %v", sessionKey, err)
		return map[string]history.AsyncTask{}
	}
	for _, c := range m.reconcile(sessionKey, tasks) {
		if _, err := m.Sessions.FinishAsyncTask(persistCtx, sessionKey, tasks[c.id]); err != nil {
			log.Printf("[async] save failed for %q: %v", sessionKey, err)
			continue
		}
		if c.pending {
			m.mu.Lock()
			delete(m.ActiveTasks, c.id)
			m.mu.Unlock()
		}
	}
	return tasks
}

// taskChange names a record SyncTasks must write back; pending marks a final
// record held on its ActiveTasks entry.
type taskChange struct {
	id      string
	pending bool
}

// reconcile overlays pending final records onto tasks and marks orphaned
// running tasks interrupted, returning what changed. A pending record the
// session no longer holds is dropped.
func (m *AsyncTaskManager) reconcile(sessionKey string, tasks map[string]history.AsyncTask) []taskChange {
	var changes []taskChange
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, at := range m.ActiveTasks {
		if at.final == nil || at.sessionKey != sessionKey {
			continue
		}
		if _, ok := tasks[id]; !ok {
			delete(m.ActiveTasks, id)
			continue
		}
		tasks[id] = *at.final
		changes = append(changes, taskChange{id: id, pending: true})
	}
	for id, t := range tasks {
		if t.Status != "running" {
			continue
		}
		if _, ok := m.ActiveTasks[id]; !ok {
			t.Status = "interrupted"
			t.Result = "Process restarted before task could finish."
			tasks[id] = t
			changes = append(changes, taskChange{id: id})
		}
	}
	return changes
}
