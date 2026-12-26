package anthropic

import (
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// The assistant turn's thinking blocks, with their signatures, are stored on
// the result and replayed ahead of the turn's tool_use on the next request.
func TestThinkingBlocks_RoundTripThroughHistory(t *testing.T) {
	res, _, err := runStream(t, streamProvider(t,
		sse("message_start", streamStart),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":1}`),
		sse("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get","input":{}}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":2}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ProviderMeta) == 0 {
		t.Fatal("thinking blocks must be returned as ProviderMeta")
	}
	assertWire(t, []history.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "toolu_1", Name: "get", Arguments: "{}"}}, ProviderMeta: res.ProviderMeta},
	}, `[
		{"role":"user","content":[{"type":"text","text":"q"}]},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"plan","signature":"sig"},
			{"type":"redacted_thinking","data":"opaque"},
			{"type":"tool_use","id":"toolu_1","name":"get","input":{}}]}
	]`)
}

func TestThinkingBlocks_ForeignOrThinkingOnlyMeta(t *testing.T) {
	// Meta another adapter wrote is ignored, not an error.
	assertWire(t, []history.Message{
		{Role: "assistant", Content: "hi", ProviderMeta: []byte(`not json`)},
	}, `[{"role":"assistant","content":[{"type":"text","text":"hi"}]}]`)
	// A turn left with only thinking has no answer to send and is dropped.
	meta := []byte(`{"anthropic_thinking":[{"type":"thinking","thinking":"x","signature":"s"}]}`)
	assertWire(t, []history.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ProviderMeta: meta},
	}, `[{"role":"user","content":[{"type":"text","text":"q"}]}]`)
}

func TestThinkingBlocks_NotKeptForFinalAnswer(t *testing.T) {
	res, _, err := runStream(t, streamProvider(t,
		sse("message_start", streamStart),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hi"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":1}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if res.Content != "hi" || res.ProviderMeta != nil {
		t.Fatalf("content %q, meta %q; want hi and no meta", res.Content, res.ProviderMeta)
	}
}
