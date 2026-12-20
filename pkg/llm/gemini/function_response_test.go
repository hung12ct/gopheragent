package gemini

import (
	"reflect"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func TestFunctionResponsePart_ErrorGoesUnderErrorKey(t *testing.T) {
	cases := []struct {
		name string
		msg  history.Message
		want map[string]any
	}{
		{"success text", history.Message{Content: "sunny"}, map[string]any{"result": "sunny"}},
		{"success object", history.Message{Content: `{"temp":21}`}, map[string]any{"temp": float64(21)}},
		{"error text", history.Message{Content: "timeout", IsError: true}, map[string]any{"error": "timeout"}},
		{"error object", history.Message{Content: `{"code":504}`, IsError: true}, map[string]any{"error": map[string]any{"code": float64(504)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := functionResponsePart(tc.msg, nil).FunctionResponse.Response
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("response = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestBuildContents_EchoesOnlyModelCallIDs(t *testing.T) {
	memory := []history.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "search", Name: "search", Arguments: `{"q":"a"}`},
			{ID: "search#2", Name: "search", Arguments: `{"q":"b"}`},
			{ID: "srv-1", Name: "search", Arguments: `{"q":"c"}`},
		}},
		{Role: "tool", ToolCallID: "search", Content: "A"},
		{Role: "tool", ToolCallID: "search#2", Content: "B"},
		{Role: "tool", ToolCallID: "srv-1", Content: "C"},
	}
	contents, _, err := buildContents(memory)
	if err != nil {
		t.Fatalf("buildContents: %v", err)
	}
	var callIDs, respIDs []string
	for _, c := range contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				callIDs = append(callIDs, p.FunctionCall.ID)
			}
			if p.FunctionResponse != nil {
				respIDs = append(respIDs, p.FunctionResponse.ID)
			}
		}
	}
	want := []string{"", "", "srv-1"}
	if !reflect.DeepEqual(callIDs, want) || !reflect.DeepEqual(respIDs, want) {
		t.Fatalf("call IDs = %q, response IDs = %q, want %q for both", callIDs, respIDs, want)
	}
}
