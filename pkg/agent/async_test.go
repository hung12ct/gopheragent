package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// ── Test helpers ────────────────────────────────────────────────────────────

// immediateProvider returns Content immediately with no tool calls.
type immediateProvider struct{ content string }

func (p *immediateProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	ch <- Event(ContentEvent{Text: p.content})
	return LLMResult{Content: p.content}, nil
}

// slowProvider blocks until ctx is cancelled or timeout elapses.
type slowProvider struct {
	called int32
}

func (p *slowProvider) GenerateStream(ctx context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	atomic.AddInt32(&p.called, 1)
	select {
	case <-ctx.Done():
		return LLMResult{}, ctx.Err()
	case <-time.After(5 * time.Second):
		ch <- Event(ContentEvent{Text: "slow done"})
		return LLMResult{Content: "slow done"}, nil
	}
}

// historyCapturingProvider records every set of messages it was given so tests
// can assert on what the worker session looked like.
type historyCapturingProvider struct {
	mu      sync.Mutex
	inputs  [][]history.Message
	content string
}

func (p *historyCapturingProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	snapshot := make([]history.Message, len(msgs))
	copy(snapshot, msgs)
	p.inputs = append(p.inputs, snapshot)
	p.mu.Unlock()
	ch <- Event(ContentEvent{Text: p.content})
	return LLMResult{Content: p.content}, nil
}

// ── Tests ───────────────────────────────────────────────────────────────────

func TestAsyncTaskManager_StartTaskReturnsUniqueID(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &immediateProvider{content: "ok"})

	seen := map[string]bool{}
	for i := range 3 {
		id, err := mgr.StartTask(context.Background(), "parent", "worker", "do something")
		if err != nil {
			t.Fatalf("StartTask #%d failed: %v", i, err)
		}
		if seen[id] {
			t.Fatalf("duplicate task_id: %s", id)
		}
		seen[id] = true
		// Nanosecond clock collisions are unlikely but possible on very fast
		// hardware — a tiny sleep hardens the test.
		time.Sleep(time.Microsecond)
	}
}

func TestAsyncTaskManager_StartTaskIsNonBlocking(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &slowProvider{})

	start := time.Now()
	_, err := mgr.StartTask(context.Background(), "parent", "worker", "slow task")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("StartTask should return immediately, took %v", time.Since(start))
	}
}

func TestAsyncTaskManager_CancelTaskStopsWorker(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &slowProvider{})

	id, err := mgr.StartTask(context.Background(), "parent", "worker", "never ending")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	// Let the worker start its first iteration.
	time.Sleep(50 * time.Millisecond)

	if err := mgr.CancelTask(context.Background(), "parent", id); err != nil {
		t.Fatalf("CancelTask failed: %v", err)
	}
	// Wait for the worker goroutine to exit and persist status.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := sm.AsyncTasks(context.Background(), "parent")
		if task, ok := tasks[id]; ok && task.Status == "cancelled" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task did not reach 'cancelled' status in time")
}

func TestAsyncTaskManager_CancelTaskReturnsErrorForUnknownID(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &immediateProvider{content: "ok"})

	err := mgr.CancelTask(context.Background(), "parent", "bogus-id")
	if err == nil {
		t.Fatal("expected error for unknown task_id, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestAsyncTaskManager_UpdateTaskDeliversInstruction(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	prov := &historyCapturingProvider{content: "ack"}
	mgr := NewAsyncTaskManager(sm, reg, prov)

	id, err := mgr.StartTask(context.Background(), "parent", "worker", "first task")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	// Give the worker time to finish its first iteration (immediate provider
	// returns with no tool calls, so the worker exits after one round).
	time.Sleep(200 * time.Millisecond)

	// The worker has already exited — UpdateTask must now report "not active".
	if err := mgr.UpdateTask("parent", id, "extra directive"); err == nil {
		t.Fatal("expected 'not active' error for a completed task")
	}
}

func TestAsyncTaskManager_CleansUpWorkerSession(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &immediateProvider{content: "ok"})

	id, err := mgr.StartTask(context.Background(), "parent", "worker", "task body")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}

	// Wait for the worker to finish and clean up.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := sm.AsyncTasks(context.Background(), "parent")
		if task, ok := tasks[id]; ok && task.Status == "success" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// GetHistory returns a fresh system-prompt-only slice when a session is
	// unknown, so length==1 with role "system" indicates the worker session
	// was deleted (not persisted state).
	hist, _ := sm.History(context.Background(), id)
	if len(hist) != 1 || hist[0].Role != "system" {
		t.Fatalf("expected worker session to be deleted, got %d msgs: %+v", len(hist), hist)
	}
}

func TestAsyncTaskManager_MaxConcurrentRejectsOverflow(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	// slowProvider keeps each worker blocked until ctx cancellation, so we can
	// saturate the semaphore deterministically.
	mgr := NewAsyncTaskManager(sm, reg, &slowProvider{}).WithMaxConcurrent(2)

	id1, err := mgr.StartTask(context.Background(), "parent", "w", "task-1")
	if err != nil {
		t.Fatalf("task-1 should start, got %v", err)
	}
	id2, err := mgr.StartTask(context.Background(), "parent", "w", "task-2")
	if err != nil {
		t.Fatalf("task-2 should start, got %v", err)
	}

	// 3rd task exceeds the cap — must be rejected, not queued.
	if _, err := mgr.StartTask(context.Background(), "parent", "w", "task-3"); err == nil {
		t.Fatal("expected StartTask to reject when cap is reached")
	} else if !strings.Contains(err.Error(), "cap reached") {
		t.Fatalf("expected 'cap reached' error, got: %v", err)
	}

	// Cancel one — a slot must free up and the next StartTask should succeed.
	if err := mgr.CancelTask(context.Background(), "parent", id1); err != nil {
		t.Fatalf("cancel task-1: %v", err)
	}
	// Wait for the cancelled goroutine to release the semaphore slot.
	deadline := time.Now().Add(2 * time.Second)
	var id3 string
	for time.Now().Before(deadline) {
		id3, err = mgr.StartTask(context.Background(), "parent", "w", "task-3b")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("expected slot to free after cancel, still got %v", err)
	}

	// Clean up remaining tasks so the test exits promptly.
	_ = mgr.CancelTask(context.Background(), "parent", id2)
	_ = mgr.CancelTask(context.Background(), "parent", id3)
}

func TestAsyncTaskManager_SyncTasksMarksOrphanedAsInterrupted(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	mgr := NewAsyncTaskManager(sm, reg, &immediateProvider{content: "ok"})

	// Simulate a persisted "running" task that isn't in ActiveTasks
	// (e.g., the process restarted mid-task).
	tasks := map[string]history.AsyncTask{
		"orphan-1": {TaskID: "orphan-1", AgentName: "w", Status: "running"},
	}
	sm.SaveAsyncTasks(context.Background(), "parent", tasks)

	got := mgr.SyncTasks(context.Background(), "parent")
	if got["orphan-1"].Status != "interrupted" {
		t.Fatalf("expected orphan marked as 'interrupted', got %q", got["orphan-1"].Status)
	}
}

func TestAsyncTaskManager_OtherSessionCannotCancelOrUpdate(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), &slowProvider{})

	id, err := mgr.StartTask(context.Background(), "owner", "worker", "long task")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	defer func() { _ = mgr.CancelTask(context.Background(), "owner", id) }()

	if err := mgr.CancelTask(context.Background(), "intruder", id); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' for another session's cancel, got %v", err)
	}
	if err := mgr.UpdateTask("intruder", id, "steer"); err == nil {
		t.Fatal("expected error for another session's update")
	}
	mgr.mu.RLock()
	_, alive := mgr.ActiveTasks[id]
	mgr.mu.RUnlock()
	if !alive {
		t.Fatal("task was cancelled by another session")
	}
}

func TestAsyncTaskManager_UpdateTaskFullQueueErrors(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), &slowProvider{})

	id, err := mgr.StartTask(context.Background(), "owner", "worker", "long task")
	if err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	defer func() { _ = mgr.CancelTask(context.Background(), "owner", id) }()

	var lastErr error
	for i := 0; i < 20 && lastErr == nil; i++ {
		lastErr = mgr.UpdateTask("owner", id, "steer")
	}
	if lastErr == nil || !strings.Contains(lastErr.Error(), "full") {
		t.Fatalf("expected 'full' error once the queue fills, got %v", lastErr)
	}
}

// failingTaskStore fails the async-task read or save on demand.
type failingTaskStore struct {
	SessionManager
	failRead, failSave bool
}

func (f *failingTaskStore) AsyncTasks(ctx context.Context, key string) (map[string]history.AsyncTask, error) {
	if f.failRead {
		return nil, errors.New("read boom")
	}
	return f.SessionManager.AsyncTasks(ctx, key)
}

func (f *failingTaskStore) SaveAsyncTasks(ctx context.Context, key string, tasks map[string]history.AsyncTask) error {
	if f.failSave {
		return errors.New("save boom")
	}
	return f.SessionManager.SaveAsyncTasks(ctx, key, tasks)
}

func TestAsyncTaskManager_StartTaskFailsOnStoreError(t *testing.T) {
	for _, tc := range []struct {
		name               string
		failRead, failSave bool
	}{{"read", true, false}, {"save", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			store := &failingTaskStore{SessionManager: history.NewInMemSessionManager("sys"), failRead: tc.failRead, failSave: tc.failSave}
			prov := &slowProvider{}
			mgr := NewAsyncTaskManager(store, tools.NewRegistry(), prov).WithMaxConcurrent(1)

			if _, err := mgr.StartTask(context.Background(), "parent", "w", "task"); err == nil {
				t.Fatal("expected StartTask to fail")
			}
			mgr.mu.RLock()
			n := len(mgr.ActiveTasks)
			mgr.mu.RUnlock()
			if n != 0 {
				t.Fatalf("expected no active tasks, got %d", n)
			}
			if len(mgr.sem) != 0 {
				t.Fatal("semaphore slot was not released")
			}
			time.Sleep(20 * time.Millisecond)
			if atomic.LoadInt32(&prov.called) != 0 {
				t.Fatal("worker ran although the start failed")
			}
		})
	}
}

// slowTaskStore widens the read-modify-write window of the task map.
type slowTaskStore struct{ SessionManager }

func (s *slowTaskStore) AsyncTasks(ctx context.Context, key string) (map[string]history.AsyncTask, error) {
	time.Sleep(2 * time.Millisecond)
	return s.SessionManager.AsyncTasks(ctx, key)
}

func TestAsyncTaskManager_ConcurrentStartsKeepEveryRecord(t *testing.T) {
	store := &slowTaskStore{SessionManager: history.NewInMemSessionManager("sys")}
	mgr := NewAsyncTaskManager(store, tools.NewRegistry(), &slowProvider{})

	const n = 8
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, err := mgr.StartTask(context.Background(), "parent", fmt.Sprintf("w%d", i), "task")
			if err != nil {
				t.Errorf("StartTask: %v", err)
			}
			ids[i] = id
		}(i)
	}
	wg.Wait()
	defer func() {
		for _, id := range ids {
			_ = mgr.CancelTask(context.Background(), "parent", id)
		}
	}()

	tasks, _ := store.AsyncTasks(context.Background(), "parent")
	for _, id := range ids {
		if _, ok := tasks[id]; !ok {
			t.Fatalf("task %s lost by a concurrent start; have %d records", id, len(tasks))
		}
	}
}

// waitInactive polls until the manager holds no running entry for id.
func waitInactive(t *testing.T, mgr *AsyncTaskManager, id string, pendingOK bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.RLock()
		at, ok := mgr.ActiveTasks[id]
		done := !ok || (pendingOK && at.final != nil)
		mgr.mu.RUnlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %s did not finish in time", id)
}

func TestAsyncTaskManager_FinishDoesNotResurrectDeletedSession(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	prov := &gateProvider{started: make(chan struct{}), release: make(chan struct{})}
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), prov)

	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if err := sm.Delete(context.Background(), "parent"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	close(prov.release)
	waitInactive(t, mgr, id, false)

	if tasks, _ := sm.AsyncTasks(context.Background(), "parent"); len(tasks) != 0 {
		t.Fatalf("deleted session came back with tasks: %+v", tasks)
	}
}

// flakyFinishStore fails FinishAsyncTask while fail is set.
type flakyFinishStore struct {
	SessionManager
	fail atomic.Bool
}

func (f *flakyFinishStore) FinishAsyncTask(ctx context.Context, key string, task history.AsyncTask) (bool, error) {
	if f.fail.Load() {
		return false, errors.New("finish boom")
	}
	return f.SessionManager.FinishAsyncTask(ctx, key, task)
}

func TestAsyncTaskManager_FailedFinalSaveIsKeptAndRetried(t *testing.T) {
	store := &flakyFinishStore{SessionManager: history.NewInMemSessionManager("sys")}
	store.fail.Store(true)
	mgr := NewAsyncTaskManager(store, tools.NewRegistry(), &immediateProvider{content: "ok"})

	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	waitInactive(t, mgr, id, true)

	if got := mgr.SyncTasks(context.Background(), "parent")[id]; got.Status != "success" || got.Result != "ok" {
		t.Fatalf("expected pending success record, got %+v", got)
	}
	store.fail.Store(false)
	mgr.SyncTasks(context.Background(), "parent")

	mgr.mu.RLock()
	_, stillHeld := mgr.ActiveTasks[id]
	mgr.mu.RUnlock()
	if stillHeld {
		t.Fatal("pending record was not dropped after a successful save")
	}
	tasks, _ := store.AsyncTasks(context.Background(), "parent")
	if tasks[id].Status != "success" {
		t.Fatalf("expected stored status success, got %+v", tasks[id])
	}
}

// steerTool blocks until release is closed, so the test can steer the
// worker while it is between model calls.
type steerTool struct{ started, release chan struct{} }

func (s *steerTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: "wait", Description: "waits", Display: tools.DefaultDisplay("wait", "waits")}
}

func (s *steerTool) Execute(_ context.Context, _ string) (tools.Result, error) {
	close(s.started)
	<-s.release
	return tools.Text("waited"), nil
}

// toolThenRecordProvider calls the wait tool once, then records what the
// model is sent and answers.
type toolThenRecordProvider struct {
	mu    sync.Mutex
	calls int
	last  []history.Message
}

func (p *toolThenRecordProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.calls == 1 {
		return LLMResult{ToolCalls: []PendingToolCall{{ID: "c1", Name: "wait", ArgsJSON: `{}`}}}, nil
	}
	p.last = append([]history.Message(nil), msgs...)
	ch <- Event(ContentEvent{Text: "done"})
	return LLMResult{Content: "done"}, nil
}

func TestAsyncTaskManager_UpdateReachesWorkerNextModelCall(t *testing.T) {
	reg := tools.NewRegistry()
	tool := &steerTool{started: make(chan struct{}), release: make(chan struct{})}
	reg.Register(tool)
	prov := &toolThenRecordProvider{}
	mgr := NewAsyncTaskManager(history.NewInMemSessionManager("sys"), reg, prov)

	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-tool.started
	if err := mgr.UpdateTask("parent", id, "go left"); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	close(tool.release)
	waitInactive(t, mgr, id, false)

	prov.mu.Lock()
	defer prov.mu.Unlock()
	for _, m := range prov.last {
		if m.Role == "user" && m.Content == "[Update from Main Agent]: go left" {
			return
		}
	}
	t.Fatalf("instruction never reached the model: %+v", prov.last)
}

// hangingTaskStore blocks AsyncTasks until release is closed.
type hangingTaskStore struct {
	SessionManager
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *hangingTaskStore) AsyncTasks(ctx context.Context, key string) (map[string]history.AsyncTask, error) {
	h.once.Do(func() { close(h.entered) })
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return h.SessionManager.AsyncTasks(ctx, key)
}

func TestAsyncTaskManager_StripeWaitHonorsCtx(t *testing.T) {
	store := &hangingTaskStore{SessionManager: history.NewInMemSessionManager("sys"), entered: make(chan struct{}), release: make(chan struct{})}
	mgr := NewAsyncTaskManager(store, tools.NewRegistry(), &slowProvider{})

	held := make(chan struct{})
	go func() {
		defer close(held)
		mgr.SyncTasks(context.Background(), "parent")
	}()
	<-store.entered

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := mgr.StartTask(ctx, "parent", "w", "task"); err == nil {
		t.Fatal("expected StartTask to give up while the stripe is held")
	}
	if got := mgr.SyncTasks(ctx, "parent"); len(got) != 0 {
		t.Fatalf("expected empty map, got %+v", got)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("waiting for the stripe ignored ctx: %v", time.Since(start))
	}
	close(store.release)
	<-held
}

func TestAsyncTaskManager_CancelKeepsAFinishedResult(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	// gateProvider ignores ctx, so the worker cannot write its own record
	// until the assertions are done.
	prov := &gateProvider{started: make(chan struct{}), release: make(chan struct{})}
	defer close(prov.release)
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), prov)
	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	// Simulate the worker storing its result just before the cancel lands.
	done := history.AsyncTask{TaskID: id, AgentName: "w", Status: "success", Result: "r"}
	if ok, err := sm.FinishAsyncTask(context.Background(), "parent", done); !ok || err != nil {
		t.Fatalf("FinishAsyncTask: %v %v", ok, err)
	}
	if err := mgr.CancelTask(context.Background(), "parent", id); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if tasks, _ := sm.AsyncTasks(context.Background(), "parent"); tasks[id].Status != "success" {
		t.Fatalf("cancel overwrote a finished result: %+v", tasks[id])
	}
}

// finalThenRecordProvider holds its first (final) answer until release is
// closed, then records the follow-up request.
type finalThenRecordProvider struct {
	started, release chan struct{}
	mu               sync.Mutex
	calls            int
	last             []history.Message
}

func (p *finalThenRecordProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	answer := "first"
	if n == 1 {
		close(p.started)
		<-p.release
	} else {
		p.mu.Lock()
		p.last = append([]history.Message(nil), msgs...)
		p.mu.Unlock()
		answer = "second"
	}
	ch <- Event(ContentEvent{Text: answer})
	return LLMResult{Content: answer}, nil
}

func TestAsyncTaskManager_UpdateDuringFinalAnswerIsRead(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	prov := &finalThenRecordProvider{started: make(chan struct{}), release: make(chan struct{})}
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), prov)

	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-prov.started
	if err := mgr.UpdateTask("parent", id, "also do X"); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	close(prov.release)
	waitInactive(t, mgr, id, false)

	tasks, _ := sm.AsyncTasks(context.Background(), "parent")
	if tasks[id].Result != "second" {
		t.Fatalf("expected the follow-up answer, got %+v", tasks[id])
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	last := prov.last[len(prov.last)-1]
	if last.Content != "[Update from Main Agent]: also do X" {
		t.Fatalf("follow-up did not carry the instruction: %+v", last)
	}
	if err := mgr.UpdateTask("parent", id, "late"); err == nil {
		t.Fatal("expected a finished task to refuse instructions")
	}
}

// steeringProvider sends the worker another instruction during every final
// answer, so its inbox is never empty when a run ends.
type steeringProvider struct {
	mgr   *AsyncTaskManager
	ready chan struct{}
	id    atomic.Value
	calls atomic.Int32
}

func (p *steeringProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	<-p.ready
	p.calls.Add(1)
	_ = p.mgr.UpdateTask("parent", p.id.Load().(string), "more")
	ch <- Event(ContentEvent{Text: "done"})
	return LLMResult{Content: "done"}, nil
}

func TestAsyncTaskManager_FollowUpRunsAreCapped(t *testing.T) {
	prov := &steeringProvider{ready: make(chan struct{})}
	mgr := NewAsyncTaskManager(history.NewInMemSessionManager("sys"), tools.NewRegistry(), prov)
	prov.mgr = mgr

	id, err := mgr.StartTask(context.Background(), "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	prov.id.Store(id)
	close(prov.ready)
	waitInactive(t, mgr, id, false)

	if got := prov.calls.Load(); got != 1+maxWorkerFollowUps {
		t.Fatalf("expected %d model calls, got %d", 1+maxWorkerFollowUps, got)
	}
}

func TestAsyncTaskManager_MaxIters(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c", Name: "nope", ArgsJSON: "{}"}}},
		{Content: "done"},
	}})
	mgr.MaxIters = 1
	id, err := mgr.StartTask(context.Background(), "parent", "worker", "t")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := sm.AsyncTasks(context.Background(), "parent")
		if task := tasks[id]; task.Status != "running" {
			if task.Status != "error" || !strings.Contains(task.Result, "maximum iterations") {
				t.Fatalf("task = %+v, want it stopped by the cap", task)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the worker did not stop")
}
