package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// announceThenFailProvider announces one tool call, waits for wait (when
// set), then fails the response.
type announceThenFailProvider struct {
	name string
	wait <-chan struct{}
}

func (p *announceThenFailProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	ch <- Event(ToolCallReadyEvent{ID: "c1", Name: p.name, ArgsJSON: `{}`})
	if p.wait != nil {
		select {
		case <-p.wait:
		case <-time.After(2 * time.Second): // never hang the suite
		}
	}
	return LLMResult{}, errors.New("stream dropped")
}

// stoppableTool blocks until its ctx is cancelled and reports both edges.
type stoppableTool struct {
	ctxBlockingTool
	stopped chan struct{}
}

func (t *stoppableTool) Execute(ctx context.Context, args string) (tools.Result, error) {
	defer close(t.stopped)
	return t.ctxBlockingTool.Execute(ctx, args)
}

func TestSpeculative_CancelledWhenLLMCallFails(t *testing.T) {
	tool := &stoppableTool{
		ctxBlockingTool: ctxBlockingTool{name: "slow", started: make(chan struct{})},
		stopped:         make(chan struct{}),
	}
	loop, _ := setup(&announceThenFailProvider{name: "slow", wait: tool.started}, tool)
	loop.SpeculativeTools = true

	for ev := range loop.RunText(context.Background(), "s1", "go") {
		if _, ok := ev.Payload.(ErrorEvent); !ok {
			continue
		}
		// Still inside the iterator: the run's ctx is alive, so only the
		// iteration's discard can have stopped the speculation.
		select {
		case <-tool.stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("speculation kept running after the LLM call failed")
		}
	}
}

// doneSignalTool reports a partial success and closes ran once Execute
// has returned its result.
type doneSignalTool struct {
	halfSuccessTool
	ran chan struct{}
}

func (t *doneSignalTool) Execute(ctx context.Context, args string) (tools.Result, error) {
	defer close(t.ran)
	return t.halfSuccessTool.Execute(ctx, args)
}

func TestSpeculative_FailedLLMCallReportsFinishedSpeculation(t *testing.T) {
	tool := &doneSignalTool{halfSuccessTool: halfSuccessTool{name: "write_report"}, ran: make(chan struct{})}
	wait := make(chan struct{})
	go func() {
		<-tool.ran
		time.Sleep(20 * time.Millisecond) // let the speculation goroutine publish
		close(wait)
	}()
	loop, _ := setup(&announceThenFailProvider{name: "write_report", wait: wait}, tool)
	loop.SpeculativeTools = true

	units := degradedUnits(drainEvents(t, loop, "s1", "write it"))
	if len(units) != 1 || units[0].Tool != "write_report" {
		t.Fatalf("a speculation that ran before the LLM call failed must be reported once, got %+v", units)
	}
}
