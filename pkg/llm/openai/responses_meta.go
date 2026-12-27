package openai

import (
	"encoding/json"
	"hash/fnv"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// responsesMeta is the message-level ProviderMeta stored on an assistant turn
// that came through the Responses API: its output items in order, which the
// API wants back in place. Reasoning is kept as received; texts and calls by
// what ties them to the message, which holds the rest.
type responsesMeta struct {
	Items    []storedItem `json:"openai_responses_items"`
	Endpoint string       `json:"endpoint"`
	Model    string       `json:"model"`    // reasoning is of use to the model it came from
	TextSum  uint64       `json:"text_sum"` // of the whole message content
}

type storedItem struct {
	Type   string          `json:"type"`
	Item   json.RawMessage `json:"item,omitempty"`    // reasoning
	ID     string          `json:"id,omitempty"`      // message, function_call
	Phase  string          `json:"phase,omitempty"`   // message
	Len    int             `json:"len,omitempty"`     // message: bytes of the content
	Text   string          `json:"text,omitempty"`    // message: its text, when not in the content
	CallID string          `json:"call_id,omitempty"` // function_call
}

// encodeItems returns the ProviderMeta for a turn, nil when its items say
// nothing the message does not.
func (p *Provider) encodeItems(items []storedItem, content string) []byte {
	// The API refuses reasoning that nothing follows.
	for len(items) > 0 && items[len(items)-1].Type == "reasoning" {
		items = items[:len(items)-1]
	}
	matters := false
	for i := range items {
		matters = matters || items[i].Type == "reasoning" || items[i].Phase != ""
	}
	if !matters {
		return nil
	}
	out, err := json.Marshal(responsesMeta{Items: items, Endpoint: p.endpoint(), Model: p.model, TextSum: textSum(content)})
	if err != nil {
		return nil
	}
	return out
}

// replayItems rebuilds the output items of an assistant turn. It reports false
// when m has none from this endpoint and model, or was edited since: the turn is then
// sent as plain text and calls, without its reasoning.
func (p *Provider) replayItems(m *history.Message) ([]any, bool) {
	if len(m.ProviderMeta) == 0 {
		return nil, false
	}
	var meta responsesMeta
	if json.Unmarshal(m.ProviderMeta, &meta) != nil || len(meta.Items) == 0 ||
		meta.Endpoint != p.endpoint() || meta.Model != p.model || meta.TextSum != textSum(m.Content) {
		return nil, false
	}
	items := make([]any, 0, len(meta.Items))
	text, calls := m.Content, m.ToolCalls
	for _, it := range meta.Items {
		switch it.Type {
		case "reasoning":
			items = append(items, it.Item)
		case "message":
			said := it.Text
			if said == "" {
				if len(text) < len(m.Content) {
					text = text[min(len(itemBreak), len(text)):]
				}
				if it.Len > len(text) {
					return nil, false
				}
				said, text = text[:it.Len], text[it.Len:]
			}
			items = append(items, inputReply{
				Type: it.Type, ID: it.ID, Role: "assistant", Status: "completed", Phase: it.Phase,
				Content: [1]inputContent{{Type: "output_text", Text: said, Annotations: []string{}}},
			})
		case "function_call":
			if len(calls) == 0 || calls[0].ID != it.CallID {
				return nil, false
			}
			items = append(items, newInputCall(&calls[0], it.ID))
			calls = calls[1:]
		}
	}
	return items, text == "" && len(calls) == 0
}

func textSum(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
