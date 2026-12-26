package anthropic

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/hung12ct/gopheragent/pkg/agent"
)

// streamReader folds one Messages stream into an LLMResult.
type streamReader struct {
	out chan<- agent.StreamEvent
	msg anthropic.Message
	// accErr is the first Accumulate failure. The SDK fails when it
	// re-marshals a block whose input JSON was cut (max_tokens or the
	// context window firing inside a tool_use), and fails again on every
	// later stop event, so msg is frozen from then on: only the stop reason
	// and usage are still read, by hand, from message_delta.
	accErr error
	// complete counts the leading content blocks that reached
	// content_block_stop intact. A tool_use at or past it is a fragment.
	complete int
}

// readStream runs the request and converts the stream.
func (p *Provider) readStream(ctx context.Context, params anthropic.MessageNewParams, out chan<- agent.StreamEvent) (agent.LLMResult, error) {
	stream := p.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	r := streamReader{out: out}
	for stream.Next() {
		r.handle(stream.Current())
	}
	// The result rides along with a stream error too: the tokens billed so
	// far are real, and a host can still show what arrived.
	if err := stream.Err(); err != nil {
		return r.result(), fmt.Errorf("anthropic: stream: %w", classifyErr(err))
	}
	return r.result(), p.finish(&r)
}

func (r *streamReader) handle(ev anthropic.MessageStreamEventUnion) {
	if r.accErr == nil {
		r.accErr = r.msg.Accumulate(ev)
	}
	switch v := ev.AsAny().(type) {
	case anthropic.MessageDeltaEvent:
		r.applyDelta(v)
	case anthropic.ContentBlockDeltaEvent:
		switch d := v.Delta.AsAny().(type) {
		case anthropic.TextDelta:
			if d.Text != "" {
				r.out <- agent.Event(agent.ContentEvent{Text: d.Text})
			}
		case anthropic.ThinkingDelta:
			// Streamed as it arrives so a host shows the model reasoning
			// (summarized thinking) instead of a silent pause.
			if d.Thinking != "" {
				r.out <- agent.Event(agent.ThoughtEvent{Message: d.Thinking})
			}
		}
	case anthropic.ContentBlockStopEvent:
		if r.accErr == nil {
			r.blockDone(int(v.Index))
		}
	}
}

// applyDelta copies the stop reason and usage of a message_delta. Accumulate
// does the same until it fails; doing it here keeps them current after.
// Input counts are cumulative and only present when they changed.
func (r *streamReader) applyDelta(v anthropic.MessageDeltaEvent) {
	r.msg.StopReason = v.Delta.StopReason
	u := &r.msg.Usage
	u.OutputTokens = v.Usage.OutputTokens
	if v.Usage.InputTokens > 0 {
		u.InputTokens = v.Usage.InputTokens
	}
	if v.Usage.CacheReadInputTokens > 0 {
		u.CacheReadInputTokens = v.Usage.CacheReadInputTokens
	}
	if v.Usage.CacheCreationInputTokens > 0 {
		u.CacheCreationInputTokens = v.Usage.CacheCreationInputTokens
	}
}

// blockDone records a finalized block. A finished tool_use is announced as
// tool_call_ready so the agent loop can start safe tools while the response
// keeps streaming.
func (r *streamReader) blockDone(idx int) {
	if idx < 0 || idx >= len(r.msg.Content) {
		return
	}
	r.complete = idx + 1
	if b := &r.msg.Content[idx]; b.Type == "tool_use" {
		r.out <- agent.Event(agent.ToolCallReadyEvent{ID: b.ID, Name: b.Name, ArgsJSON: string(b.Input)})
	}
}

// result extracts the text and the complete tool calls. A tool_use that never
// finalized is dropped: its input still holds the "{}" placeholder from
// content_block_start, and dispatching it would run the tool without the
// arguments the model was writing.
func (r *streamReader) result() agent.LLMResult {
	var text strings.Builder
	var calls []agent.PendingToolCall
	for i := range r.msg.Content {
		b := &r.msg.Content[i]
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			if i < r.complete {
				calls = append(calls, agent.PendingToolCall{ID: b.ID, Name: b.Name, ArgsJSON: string(b.Input)})
			}
		}
	}
	res := agent.LLMResult{Content: text.String(), ToolCalls: calls, Usage: tokenUsage(r.msg.Usage)}
	if len(calls) > 0 {
		// Only a tool loop needs its thinking back. On a final answer it
		// would be stored and sent again with every later request.
		res.ProviderMeta = encodeThinking(r.msg.Content, r.complete)
	}
	return res
}

// droppedToolUse reports whether result left out a cut tool_use.
func (r *streamReader) droppedToolUse() bool {
	for i := r.complete; i < len(r.msg.Content); i++ {
		if r.msg.Content[i].Type == "tool_use" {
			return true
		}
	}
	return false
}

// finish classifies how the stream ended. A capped or refused response is a
// prefix, not an answer: returning it as a success is what turns a
// truncation into a decode error several layers up, naming the caller's
// schema instead of the real cause. The partial rides on the result so a
// host can still show what arrived.
func (p *Provider) finish(r *streamReader) error {
	reason := r.msg.StopReason
	if reason == anthropic.StopReasonMaxTokens {
		ev := agent.LimitExhaustedEvent{Kind: agent.LimitKindProviderMaxTokens, Limit: int(p.MaxTokens)}
		if r.droppedToolUse() {
			ev.Reason = agent.LimitReasonIncompleteToolUse
		}
		r.out <- agent.Event(ev)
	}
	if reason == "" {
		// The SDK ends a stream the server closed cleanly mid-response (proxy
		// idle timeout, load-balancer drain) without an error, so a missing
		// stop reason is the only sign the answer is cut. Transport-class,
		// so the retry layer treats it as transient.
		return fmt.Errorf("anthropic: stream ended without stop_reason: %w", io.ErrUnexpectedEOF)
	}
	if err := stopReasonErr(reason); err != nil {
		return err
	}
	if r.accErr != nil {
		return fmt.Errorf("anthropic: accumulate stream: %w", r.accErr)
	}
	return nil
}
