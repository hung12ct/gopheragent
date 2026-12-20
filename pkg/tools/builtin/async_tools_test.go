package builtin

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// blockProvider holds every model call until ctx is cancelled.
type blockProvider struct{}

func (blockProvider) GenerateStream(ctx context.Context, _ []history.Message, _ *tools.Registry, _ chan<- agent.StreamEvent) (agent.LLMResult, error) {
	<-ctx.Done()
	return agent.LLMResult{}, ctx.Err()
}

func TestAsyncTools_RunningAnswersArePending(t *testing.T) {
	mgr := agent.NewAsyncTaskManager(history.NewInMemSessionManager("sys"), tools.NewRegistry(), blockProvider{})
	ctx := agent.WithSessionKey(context.Background(), "parent")
	id, err := mgr.StartTask(ctx, "parent", "w", "task")
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	defer func() { _ = mgr.CancelTask(ctx, "parent", id) }()

	check, err := NewCheckAsyncTaskTool(mgr).Execute(ctx, `{"task_id":"`+id+`"}`)
	if err != nil || !check.Pending {
		t.Fatalf("check of a running task: Pending=%v err=%v", check.Pending, err)
	}
	update, err := NewUpdateAsyncTaskTool(mgr).Execute(ctx, `{"task_id":"`+id+`","instruction":"go"}`)
	if err != nil || !update.Pending {
		t.Fatalf("update: Pending=%v err=%v", update.Pending, err)
	}
}
