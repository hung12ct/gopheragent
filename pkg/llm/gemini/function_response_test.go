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
