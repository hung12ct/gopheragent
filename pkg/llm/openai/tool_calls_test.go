package openai

import (
	"strconv"
	"testing"
)

// toolCallChunk renders one streamed tool-call delta.
func toolCallChunk(index int, id, name, args string) string {
	return `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":` +
		strconv.Itoa(index) + `,"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":"` + args + `"}}]}}]}`
}

const toolCallsStop = `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`

func TestGenerateStream_EmptyToolArgsBecomeEmptyObject(t *testing.T) {
	p := streamProvider(t, toolCallChunk(0, "call_1", "ping", ""), toolCallsStop)
	res, _, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ArgsJSON != "{}" {
		t.Fatalf("want one call with {} args, got %+v", res.ToolCalls)
	}
}
