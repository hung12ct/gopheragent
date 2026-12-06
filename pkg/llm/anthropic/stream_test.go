package anthropic

import (
	"errors"
	"io"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

const streamStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`

// cutToolUseStream is a text block followed by a tool_use whose input JSON
// the stop reason cut mid-object.
func cutToolUseStream(stopReason string) []string {
	return []string{
		sse("message_start", streamStart),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"writing"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_cut","name":"write","input":{}}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"body\":\"ab"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":1}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stopReason+`"},"usage":{"output_tokens":1024}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	}
}

func TestGenerateStream_CompleteToolUseIsReturned(t *testing.T) {
	res, events, err := runStream(t, streamProvider(t,
		sse("message_start", streamStart),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get","input":{}}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":1}"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "toolu_1" || res.ToolCalls[0].ArgsJSON != `{"q":1}` {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	var ready int
	for _, ev := range events {
		if _, ok := ev.Payload.(agent.ToolCallReadyEvent); ok {
			ready++
		}
	}
	if ready != 1 {
		t.Fatalf("want 1 tool_call_ready, got %d", ready)
	}
}

// A context-window stop is its own kind, cuts a tool call like max_tokens
// does, and is not reported as a MaxTokens cap.
func TestGenerateStream_ContextWindowStop(t *testing.T) {
	res, events, err := runStream(t, streamProvider(t, cutToolUseStream("model_context_window_exceeded")...))
	if !errors.Is(err, agent.ErrLLMContextWindow) || errors.Is(err, agent.ErrLLMTruncated) {
		t.Fatalf("want ErrLLMContextWindow only, got %v", err)
	}
	if len(res.ToolCalls) != 0 {
		t.Fatalf("cut tool call must be dropped, got %+v", res.ToolCalls)
	}
	for _, ev := range events {
		if _, ok := ev.Payload.(agent.LimitExhaustedEvent); ok {
			t.Fatal("a context-window stop must not emit a MaxTokens limit event")
		}
	}
}

// A stream closed cleanly before message_delta carries no stop reason; the
// partial must not pass for a complete answer.
func TestGenerateStream_StreamEndedWithoutStopReason(t *testing.T) {
	frames := textStream("half an ans", "end_turn")[:4]
	res, _, err := runStream(t, streamProvider(t, frames...))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("want io.ErrUnexpectedEOF, got %v", err)
	}
	if res.Content != "half an ans" || res.Usage.PromptTokens != 10 {
		t.Fatalf("partial result must ride along, got %+v", res)
	}
}

// An error event inside a 200 stream is classified, and the usage billed in
// message_start comes back with it.
func TestGenerateStream_MidStreamErrorEvent(t *testing.T) {
	tests := []struct {
		errType string
		want    error
	}{
		{"overloaded_error", agent.ErrLLMOverloaded},
		{"rate_limit_error", agent.ErrLLMRateLimited},
	}
	for _, tt := range tests {
		t.Run(tt.errType, func(t *testing.T) {
			frames := append(textStream("par", "end_turn")[:3],
				sse("error", `{"type":"error","error":{"type":"`+tt.errType+`","message":"busy"}}`))
			res, _, err := runStream(t, streamProvider(t, frames...))
			if !errors.Is(err, tt.want) {
				t.Fatalf("want %v, got %v", tt.want, err)
			}
			if res.Usage.PromptTokens != 10 || res.Content != "par" {
				t.Fatalf("partial result must ride along, got %+v", res)
			}
		})
	}
}

func TestGenerateStream_ThinkingDeltaIsAThought(t *testing.T) {
	_, events, err := runStream(t, streamProvider(t,
		sse("message_start", streamStart),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me see"}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	for _, ev := range events {
		if th, ok := ev.Payload.(agent.ThoughtEvent); ok && th.Message == "let me see" {
			return
		}
	}
	t.Fatal("thinking_delta must be streamed as a ThoughtEvent")
}

// max_tokens inside a tool_use input: the cut call must not be returned
// (it would be dispatched with "{}"), and usage must be the billed total.
func TestGenerateStream_CutToolUseIsDropped(t *testing.T) {
	res, events, err := runStream(t, streamProvider(t, cutToolUseStream("max_tokens")...))
	if !errors.Is(err, agent.ErrLLMTruncated) {
		t.Fatalf("want ErrLLMTruncated, got %v", err)
	}
	if len(res.ToolCalls) != 0 {
		t.Fatalf("cut tool call must be dropped, got %+v", res.ToolCalls)
	}
	if res.Content != "writing" {
		t.Fatalf("content = %q", res.Content)
	}
	if res.Usage.CompletionTokens != 1024 {
		t.Fatalf("completion tokens = %d, want 1024 from message_delta", res.Usage.CompletionTokens)
	}
	var limits []agent.LimitExhaustedEvent
	for _, ev := range events {
		if l, ok := ev.Payload.(agent.LimitExhaustedEvent); ok {
			limits = append(limits, l)
		}
		if r, ok := ev.Payload.(agent.ToolCallReadyEvent); ok {
			t.Fatalf("cut call must not be announced ready: %+v", r)
		}
	}
	if len(limits) != 1 || limits[0].Reason != agent.LimitReasonIncompleteToolUse {
		t.Fatalf("want one incomplete-tool-use limit event, got %+v", limits)
	}
}
