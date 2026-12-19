package agent

import "github.com/hung12ct/gopheragent/pkg/tools"

// runState is what one run keeps across its iterations. Only the loop
// goroutine touches it.
type runState struct {
	// selection is the ToolSelector's pick, made at the run's first call:
	// the query is the latest user message, which does not change within a
	// run. Nil until then.
	selection *tools.Registry

	// llmChecked is set when the run start already passed the
	// BeforeLLMHooks for the first call, which then does not ask again.
	llmChecked bool
}
