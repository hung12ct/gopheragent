package openai

import (
	"encoding/json"
	"strings"
)

// reasoningMeta is the message-level ProviderMeta this adapter stores on an
// assistant turn whose endpoint streamed reasoning_content. DeepSeek's
// thinking models refuse a request with tools that omits it from any earlier
// turn, while other endpoints refuse the field itself, so it is sent back
// only to the endpoint it came from.
type reasoningMeta struct {
	Reasoning string `json:"openai_reasoning_content"`
	Endpoint  string `json:"endpoint"`
}

// encodeReasoning returns the ProviderMeta for a turn, nil without reasoning.
func (p *Provider) encodeReasoning(text string) []byte {
	if text == "" {
		return nil
	}
	out, err := json.Marshal(reasoningMeta{Reasoning: text, Endpoint: p.endpoint()})
	if err != nil {
		return nil
	}
	return out
}

// reasoningFor returns the reasoning_content to send with a turn that has
// meta: none when another adapter or endpoint wrote it.
func (p *Provider) reasoningFor(meta []byte) string {
	if len(meta) == 0 {
		return ""
	}
	var m reasoningMeta
	if json.Unmarshal(meta, &m) != nil || m.Endpoint != p.endpoint() {
		return ""
	}
	return m.Reasoning
}

// endpoint identifies the configured endpoint, "" being OpenAI's default. A
// trailing slash makes no difference.
func (p *Provider) endpoint() string {
	return strings.TrimRight(strings.TrimSpace(p.cfg.baseURL), "/")
}

// optionalText is a string field no API reference pins down across
// endpoints. Any other JSON type reads as empty rather than failing the
// chunk that carries it.
type optionalText string

func (s *optionalText) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = ""
	}
	*s = optionalText(text)
	return nil
}
