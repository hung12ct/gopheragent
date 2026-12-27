package agent

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"strings"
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
	// the worker. Buffered; UpdateTask refuses an instruction when it is
	// full. The worker drains it before each of its model calls (see
	// AgentLoop.Inbox); one that arrives while it produces its final answer
	// starts a follow-up run on the worker session (up to maxWorkerFollowUps;
	// later ones are logged and dropped). Once the worker has finished,
	// UpdateTask refuses new instructions.
	InstructionChan chan string

	// sessionKey is the parent session that owns the task. Cancel and update
	// requests from any other session are refused as "not found".
	sessionKey string
	// final is the worker's last record when every attempt to save it
	// failed. Set (under AsyncTaskManager.mu) only after the worker exited;
	// SyncTasks keeps retrying it and reports it meanwhile.
	final *history.AsyncTask
	// closed is set (under AsyncTaskManager.mu) once the worker took its
	// last instructions; UpdateTask then refuses rather than queue one
	// nobody reads.
	closed bool
}

// drain returns every instruction waiting on the channel without blocking.
func (t *ActiveTask) drain() []string {
	var out []string
	for {
		select {
		case inst := <-t.InstructionChan:
			out = append(out, inst)
		default:
			return out
		}
	}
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

	// MaxIters caps each worker's iterations. 0 means 20. Set it before the
	// first task starts.
	MaxIters int

	sem chan struct{}

	// stripes serialize every read-modify-write of one session's task map.
	// A stripe is held across the store I/O on purpose, because that I/O is
	// exactly what it serializes; asyncStoreTimeout bounds each hold, and
	// taking one honors ctx. Striped by key hash: fixed memory, no
	// allocation, and unrelated sessions rarely share a stripe. Per process
	// only; it does not guard several processes sharing one store.
	stripes     [sessionLockStripes]chan struct{}
	stripesOnce sync.Once
}

const sessionLockStripes = 64

// asyncStoreTimeout bounds every task-map store call made under a stripe,
// so a hung backend cannot hold the stripe (and every session hashed to it)
// forever.
const asyncStoreTimeout = 10 * time.Second

// storeCtx strips ctx's cancellation (the write must outlive the request)
// but bounds it by asyncStoreTimeout.
func storeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), asyncStoreTimeout)
}

// lockSession takes the stripe guarding sessionKey's task map (FNV-1a), or
// returns ctx's error if ctx ends first. Release with unlockSession.
func (m *AsyncTaskManager) lockSession(ctx context.Context, sessionKey string) (chan struct{}, error) {
	m.stripesOnce.Do(func() {
		for i := range m.stripes {
			m.stripes[i] = make(chan struct{}, 1)
		}
	})
	h := uint32(2166136261)
	for i := 0; i < len(sessionKey); i++ {
		h ^= uint32(sessionKey[i])
		h *= 16777619
	}
	stripe := m.stripes[h%sessionLockStripes]
	select {
	case stripe <- struct{}{}:
		return stripe, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("agent: lock async tasks of %q: %w", sessionKey, ctx.Err())
	}
}

// unlockSession releases a stripe taken by lockSession.
func unlockSession(stripe chan struct{}) { <-stripe }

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

	if err := m.recordStart(parentCtx, sessionKey, taskID, agentName); err != nil {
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
func (m *AsyncTaskManager) recordStart(parentCtx context.Context, sessionKey, taskID, agentName string) error {
	stripe, err := m.lockSession(parentCtx, sessionKey)
	if err != nil {
		return err
	}
	defer unlockSession(stripe)
	ctx, cancel := storeCtx(parentCtx)
	defer cancel()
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
	workerLoop.MaxIters = cmp.Or(m.MaxIters, 20)
	workerLoop.EmitThoughts = false
	workerLoop.DynamicContext = DynamicContextFuncFromContext(ctx)

	workerLoop.Inbox = task.drain

	instruction := fmt.Sprintf("[%s Async Worker]\nTask: %s", agentName, initialDesc)
	result, err := m.runWorker(ctx, workerLoop, task, workerSessionKey, instruction)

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
	// cancelled mid-run. storeCtx keeps the caller-supplied values (user_id
	// etc.) so a value-aware session manager still sees them.
	m.finishTask(ctx, task, history.AsyncTask{
		TaskID:    taskID,
		AgentName: agentName,
		Status:    finalStatus,
		Result:    finalResult,
	})
}

// maxWorkerFollowUps caps the re-runs runWorker makes for instructions that
// arrived during a worker's final answer.
const maxWorkerFollowUps = 3

// runWorker runs the worker and, while instructions arrived during a run's
// final answer, runs it again on the same session with them, at most
// maxWorkerFollowUps times. The last check closes the inbox under m.mu, so an
// instruction is either read here or refused by UpdateTask.
func (m *AsyncTaskManager) runWorker(ctx context.Context, workerLoop *AgentLoop, task *ActiveTask, sessionKey, instruction string) (string, error) {
	result, err := workerLoop.RunIteration(ctx, sessionKey, instruction)
	for follow := 0; err == nil && follow < maxWorkerFollowUps; follow++ {
		pending := m.drainOrClose(task)
		if len(pending) == 0 {
			return result, nil
		}
		for i, inst := range pending {
			pending[i] = "[Update from Main Agent]: " + inst
		}
		result, err = workerLoop.RunIteration(ctx, sessionKey, strings.Join(pending, "\n"))
	}
	// Failed, cancelled or out of follow-ups: what is still queued is dropped.
	m.mu.Lock()
	dropped := len(task.drain())
	task.closed = true
	m.mu.Unlock()
	if dropped > 0 {
		log.Printf("[async] task %q dropped %d accepted instruction(s): worker ended (err=%v)", sessionKey, dropped, err)
	}
	return result, err
}

// drainOrClose takes the waiting instructions, or marks the inbox closed
// when there are none.
func (m *AsyncTaskManager) drainOrClose(task *ActiveTask) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := task.drain()
	if len(pending) == 0 {
		task.closed = true
	}
	return pending
}

// finishAttempts bounds the retries of a worker's final record write.
const finishAttempts = 3

// finishTask stores the worker's final record and drops its ActiveTasks
// entry. When every attempt fails, the record stays on the entry so SyncTasks
// reports and retries it instead of calling the task interrupted. One
// asyncStoreTimeout bounds the wait for the stripe and every attempt.
func (m *AsyncTaskManager) finishTask(workerCtx context.Context, task *ActiveTask, final history.AsyncTask) {
	ctx, cancel := storeCtx(workerCtx)
	defer cancel()
	err := m.finishWithRetry(ctx, task.sessionKey, final)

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

// finishWithRetry writes final under the session's stripe, retrying with a
// short backoff until finishAttempts or ctx runs out.
func (m *AsyncTaskManager) finishWithRetry(ctx context.Context, sessionKey string, final history.AsyncTask) error {
	stripe, err := m.lockSession(ctx, sessionKey)
	if err != nil {
		return err
	}
	defer unlockSession(stripe)
	for attempt := range finishAttempts {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 50 * time.Millisecond):
			case <-ctx.Done():
				return fmt.Errorf("agent: finish task %q: %w (last: %w)", final.TaskID, ctx.Err(), err)
			}
		}
		if _, err = m.Sessions.FinishAsyncTask(ctx, sessionKey, final); err == nil {
			return nil
		}
	}
	return err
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

	// The worker is already stopping and records "cancelled" itself, so a
	// failure below is logged rather than returned.
	stripe, err := m.lockSession(ctx, sessionKey)
	if err != nil {
		log.Printf("[async] %v", err)
		return nil
	}
	defer unlockSession(stripe)
	persistCtx, cancel := storeCtx(ctx)
	defer cancel()
	tasks, err := m.Sessions.AsyncTasks(persistCtx, sessionKey)
	if err != nil {
		log.Printf("[async] read tasks failed for %q: %v", sessionKey, err)
		return nil
	}
	// Only a still-running record is marked: the worker may have stored its
	// result between the cancel above and taking the stripe.
	if task, exists := tasks[taskID]; exists && task.Status == "running" {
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
	// The send stays under the read lock so it cannot slip in after the
	// worker closed its inbox (drainOrClose holds the write lock).
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, ok := m.ActiveTasks[taskID]
	if !ok || task.sessionKey != sessionKey || task.final != nil || task.closed {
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
// request-scoped teardown; waiting for another writer of the session's
// tasks honors ctx, and an empty map is returned if it ends first.
func (m *AsyncTaskManager) SyncTasks(ctx context.Context, sessionKey string) map[string]history.AsyncTask {
	stripe, err := m.lockSession(ctx, sessionKey)
	if err != nil {
		log.Printf("[async] %v", err)
		return map[string]history.AsyncTask{}
	}
	defer unlockSession(stripe)
	persistCtx, cancel := storeCtx(ctx)
	defer cancel()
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
