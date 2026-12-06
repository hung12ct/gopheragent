package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// failingSaves wraps a session manager and fails every save after the
// first okSaves succeed.
type failingSaves struct {
	*history.InMemSessionManager
	okSaves int32
	saves   atomic.Int32
}

func (f *failingSaves) SaveHistory(ctx context.Context, key string, msgs []history.Message) error {
	if f.saves.Add(1) > f.okSaves {
		return errors.New("disk full")
	}
	return f.InMemSessionManager.SaveHistory(ctx, key, msgs)
}

// A failed save of the assistant tool-call message must end the run before
// any tool runs: its side effects would have nothing on record.
func TestSaveFailure_BeforeToolsEndsRun(t *testing.T) {
	ct := &countingTool{name: "counter"}
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "counter", ArgsJSON: `{}`}}},
		{Content: "final"},
	}}
	loop, sm := setup(provider, ct)
	loop.Sessions = &failingSaves{InMemSessionManager: sm, okSaves: 1} // user-message save only

	_, err := loop.RunIteration(context.Background(), "s1", "go")
	if !errors.Is(err, ErrSaveHistory) {
		t.Fatalf("err = %v, want ErrSaveHistory", err)
	}
	if n := ct.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d time(s) after its call could not be saved", n)
	}
}

// A final answer that cannot be saved must end in an error, not Done.
func TestSaveFailure_FinalAnswerIsNotDone(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{{Content: "answer"}}}
	loop, sm := setup(provider)
	loop.Sessions = &failingSaves{InMemSessionManager: sm, okSaves: 1}

	var sawDone bool
	var gotErr error
	for ev := range loop.RunText(context.Background(), "s1", "hi") {
		switch p := ev.Payload.(type) {
		case DoneEvent:
			sawDone = true
		case ErrorEvent:
			gotErr = p.Err
		}
	}
	if sawDone {
		t.Fatal("DoneEvent emitted for an answer that was never saved")
	}
	if !errors.Is(gotErr, ErrSaveHistory) {
		t.Fatalf("err = %v, want ErrSaveHistory", gotErr)
	}
}

// A failed checkpoint between dependent waves ends the turn before the
// next wave runs: that wave's side effects would have nothing on record.
func TestSaveFailure_CheckpointStopsNextWave(t *testing.T) {
	second := &countingTool{name: "counter"}
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "echo", ArgsJSON: `{"q":"a"}`},
			{ID: "c2", Name: "counter", ArgsJSON: `{"prev":"<output_of:c1>"}`},
		}},
		{Content: "final"},
	}}
	loop, sm := setup(provider, &echoTool{name: "echo"}, second)
	loop.Sessions = &failingSaves{InMemSessionManager: sm, okSaves: 2} // user msg + tool-call msg

	_, err := loop.RunIteration(context.Background(), "s1", "go")
	if !errors.Is(err, ErrSaveHistory) {
		t.Fatalf("err = %v, want ErrSaveHistory", err)
	}
	if n := second.calls.Load(); n != 0 {
		t.Fatalf("second wave ran %d time(s) after its checkpoint failed", n)
	}
}
