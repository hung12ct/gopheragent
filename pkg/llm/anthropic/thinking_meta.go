package anthropic

import (
	"encoding/json"

	"github.com/anthropics/anthropic-sdk-go"
)

// thinkingMeta is the message-level ProviderMeta this adapter stores on an
// assistant turn: its thinking blocks, verbatim with their signatures. The
// API expects them back, in front of the turn's other blocks, while a tool
// loop is running; without them the model loses its reasoning between tool
// calls. The key namespaces the payload so another adapter's meta is never
// mistaken for it.
type thinkingMeta struct {
	Blocks []thinkingBlock `json:"anthropic_thinking"`
}

// thinkingBlock is one thinking or redacted_thinking block.
type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// encodeThinking returns the ProviderMeta for the first n blocks of content,
// or nil when they hold no thinking.
func encodeThinking(content []anthropic.ContentBlockUnion, n int) []byte {
	var meta thinkingMeta
	for i := range content[:n] {
		b := &content[i]
		switch b.Type {
		case "thinking":
			meta.Blocks = append(meta.Blocks, thinkingBlock{Type: b.Type, Thinking: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			meta.Blocks = append(meta.Blocks, thinkingBlock{Type: b.Type, Data: b.Data})
		}
	}
	if len(meta.Blocks) == 0 {
		return nil
	}
	out, err := json.Marshal(meta)
	if err != nil {
		return nil
	}
	return out
}

// thinkingBlocks decodes ProviderMeta back into request blocks, in a slice
// with room for extra more. Meta this adapter did not write yields none: the
// turn is then sent without thinking, which the API accepts.
func thinkingBlocks(meta []byte, extra int) []anthropic.ContentBlockParamUnion {
	var m thinkingMeta
	if len(meta) > 0 && json.Unmarshal(meta, &m) != nil {
		m.Blocks = nil
	}
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Blocks)+extra)
	for _, b := range m.Blocks {
		switch b.Type {
		case "thinking":
			blocks = append(blocks, anthropic.NewThinkingBlock(b.Signature, b.Thinking))
		case "redacted_thinking":
			blocks = append(blocks, anthropic.NewRedactedThinkingBlock(b.Data))
		}
	}
	return blocks
}
