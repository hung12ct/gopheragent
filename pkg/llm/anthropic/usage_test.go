package anthropic

import (
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// input_tokens counts only the uncached tail; PromptTokens must include the
// cached prefix so budgets see the real prompt size.
func TestGenerateStream_UsageIncludesCacheTokens(t *testing.T) {
	p := streamProvider(t,
		sse("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":5,"cache_read_input_tokens":3200,"cache_creation_input_tokens":100,"output_tokens":1}}}`),
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
		sse("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`),
		sse("message_stop", `{"type":"message_stop"}`),
	)
	res, _, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	want := agent.TokenUsage{PromptTokens: 3305, CompletionTokens: 7, TotalTokens: 3312, CacheReadTokens: 3200, CacheWriteTokens: 100}
	if res.Usage != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
}
