package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// ErrToolPanicked marks a tool call whose Execute panicked. The panic is
// recovered and the call fails like any other tool error, so the model
// reads it as a result and the run continues; hosts match it with
// errors.Is through OnToolResult.
var ErrToolPanicked = errors.New("agent: tool panicked")

// executeTool runs tool.Execute and turns a panic into an error wrapping
// ErrToolPanicked. Tool calls run on their own goroutines (wave and
// speculation), where an unrecovered panic is fatal to the whole process
// rather than to one run. The stack goes to the log, not to the model.
func executeTool(ctx context.Context, tool tools.Tool, name, argsJSON string) (res tools.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[gopheragent] tool %q panicked: %v\n%s", name, r, debug.Stack())
			res, err = tools.Result{}, fmt.Errorf("%w: %s: %v", ErrToolPanicked, name, r)
		}
	}()
	return tool.Execute(ctx, argsJSON)
}
