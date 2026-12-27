package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/internal/retryafter"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/sashabaranov/go-openai"
)

// API selects the OpenAI API a Provider generates through.
type API int

const (
	// APIAuto is the default. On OpenAI's own endpoint it is APIResponses for
	// GPT-6 and later and for the -pro and -codex variants, and
	// APIChatCompletions for the older ones. WithSeed keeps it on
	// APIChatCompletions, the only one with a seed, except for the variants
	// that API does not serve: New refuses those. On any other endpoint it is
	// APIChatCompletions.
	APIAuto API = iota
	// APIChatCompletions is POST /chat/completions, which compatible
	// endpoints implement.
	APIChatCompletions
	// APIResponses is POST /responses. The larger GPT-6 models accept
	// function tools only here. Nothing is stored at OpenAI: the model's
	// reasoning comes back encrypted, is kept in the message's ProviderMeta,
	// and is sent again with the turn.
	APIResponses
)

// WithAPI overrides the API chosen for the model and endpoint.
func WithAPI(api API) Option {
	return providerOptionFunc(func(p *Provider) { p.api = api })
}

// WithReasoningSummary asks for a summary of the model's reasoning ("auto",
// "concise" or "detailed"), streamed as ThoughtEvent. Off by default, as
// OpenAI gives summaries of some models to verified organizations only and
// refuses the request otherwise. Used by APIResponses; Chat Completions has
// no such setting.
func WithReasoningSummary(summary string) Option {
	return providerOptionFunc(func(p *Provider) { p.summary = summary })
}

// usesResponses resolves the configured API.
func (p *Provider) usesResponses() bool {
	if p.api != APIAuto {
		return p.api == APIResponses
	}
	return isOpenAIEndpoint(p.endpoint()) &&
		(responsesOnly(p.model) || p.seed == nil && prefersResponses(p.model))
}

// baseModel is the model's name in lower case; for a fine-tune, that of the
// model it was made from, without the names its owner chose.
func baseModel(model string) string {
	m, tuned := strings.CutPrefix(strings.ToLower(model), "ft:")
	if tuned {
		m, _, _ = strings.Cut(m, ":")
	}
	return m
}

// responsesOnly reports whether Chat Completions does not serve model.
func responsesOnly(model string) bool {
	m := baseModel(model)
	return strings.Contains(m, "-pro") || strings.Contains(m, "-codex") || strings.Contains(m, "deep-research")
}

// prefersResponses reports whether model is better served by the Responses
// API. The list of the older families is closed, so a new model gets the API
// that OpenAI adds new features to.
func prefersResponses(model string) bool {
	m := baseModel(model)
	for _, older := range []string{"gpt-3", "gpt-4", "gpt-5", "chatgpt-", "o1", "o3", "o4"} {
		if strings.HasPrefix(m, older) {
			return false
		}
	}
	return true
}

// responsesEffort is reasoningEffort for the Responses API, where the GPT
// families since GPT-5 take tools at every effort, so a ThinkingBudget applies
// to them too. The -chat variants do not reason, and the -pro ones take only
// the higher levels.
func (p *Provider) responsesEffort(ctx context.Context) string {
	m := baseModel(p.model)
	if p.effort == "" && strings.Contains(m, "-pro") {
		return ""
	}
	if effort := p.reasoningEffort(ctx); effort != "" {
		return effort
	}
	if !strings.HasPrefix(m, "gpt-") || strings.HasPrefix(m, "gpt-3") || strings.HasPrefix(m, "gpt-4") ||
		strings.Contains(m, "-chat") {
		return ""
	}
	return effortForBudget(agent.ThinkingBudgetFromContext(ctx))
}

// responsesClient sends requests to the Responses API, which the SDK does not
// cover, through the SDK client's transport chain.
type responsesClient struct {
	doer openai.HTTPDoer
	url  string
	key  string
}

// responsesRequest is the request body.
type responsesRequest struct {
	Model       string              `json:"model"`
	Input       []any               `json:"input"`
	Tools       []responsesTool     `json:"tools,omitempty"`
	ToolChoice  string              `json:"tool_choice,omitempty"`
	Text        *responsesText      `json:"text,omitempty"`
	Reasoning   *responsesReasoning `json:"reasoning,omitempty"`
	Temperature *float64            `json:"temperature,omitempty"`
	TopP        *float64            `json:"top_p,omitempty"`
	MaxTokens   int                 `json:"max_output_tokens,omitempty"`
	Stream      bool                `json:"stream"`
	Store       bool                `json:"store"` // always false, and always sent: the default is true
}

type responsesTool struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
	// Strict is always sent as false, which is what Chat Completions assumes.
	// Left out, this API makes optional arguments required and nullable, and
	// the tool is called with nulls its schema forbids.
	Strict bool `json:"strict"`
}

type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responsesText struct {
	Format responsesFormat `json:"format"`
}

type responsesFormat struct {
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// inputMessage is a message given to the model. Content is a string or
// []inputPart.
type inputMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type inputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// inputReply is a text the model wrote, as the output item it was.
type inputReply struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Status  string          `json:"status"`
	Phase   string          `json:"phase,omitempty"`
	Content [1]inputContent `json:"content"`
}

type inputContent struct {
	Type        string   `json:"type"`
	Text        string   `json:"text"`
	Annotations []string `json:"annotations"`
}

type inputCall struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type inputCallOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// generateResponses is GenerateStream through the Responses API.
func (p *Provider) generateResponses(ctx context.Context, memory []history.Message, availableTools *tools.Registry, out chan<- agent.StreamEvent) (agent.LLMResult, error) {
	req, err := p.responsesRequest(ctx, memory, availableTools)
	if err != nil {
		return agent.LLMResult{}, err
	}
	var slot retryafter.Slot
	body, err := p.responses.open(retryafter.WithSlot(ctx, &slot), req)
	if err != nil {
		return agent.LLMResult{}, fmt.Errorf("openai streaming error: %w", retryafter.Wrap(classifyErr(err), slot.After))
	}
	defer body.Close()

	out <- agent.Event(agent.ThoughtEvent{Message: "Analyzing with OpenAI..."})

	acc := responsesAcc{out: out, structured: req.Text != nil}
	if err := acc.read(body); err != nil {
		return agent.LLMResult{Content: acc.content.String(), Usage: acc.usage}, err
	}
	return acc.finish(p)
}

func (p *Provider) responsesRequest(ctx context.Context, memory []history.Message, availableTools *tools.Registry) (*responsesRequest, error) {
	req := &responsesRequest{
		Model:       p.model,
		Input:       make([]any, 0, len(memory)),
		Temperature: p.temperature,
		TopP:        p.topP,
		MaxTokens:   p.maxTokens,
		Stream:      true,
	}
	for i := range memory {
		var err error
		if req.Input, err = p.appendInput(req.Input, &memory[i]); err != nil {
			return nil, err
		}
	}
	if availableTools != nil {
		for _, t := range availableTools.All() {
			desc := t.Descriptor()
			req.Tools = append(req.Tools, responsesTool{
				Type: "function", Name: desc.Name, Description: desc.Description,
				Parameters: functionParameters(desc.Parameters),
			})
		}
	}
	if len(req.Tools) > 0 && agent.NoToolCallsFromContext(ctx) {
		req.ToolChoice = "none" // tools stay declared so the cached prefix holds
	}
	if effort := p.responsesEffort(ctx); effort != "" || p.summary != "" {
		req.Reasoning = &responsesReasoning{Effort: effort, Summary: p.summary}
	}
	return req, p.applyResponsesFormat(ctx, req)
}

// applyResponsesFormat is structuredOutputFor for the Responses API.
func (p *Provider) applyResponsesFormat(ctx context.Context, req *responsesRequest) error {
	so := agent.StructuredOutputFromContext(ctx)
	if so == nil {
		return nil
	}
	switch p.jsonMode {
	case JSONModeSchema:
		name := so.Name
		if name == "" {
			name = "response"
		}
		// Strict is sent even when false: this API's default is not
		// documented consistently.
		req.Text = &responsesText{Format: responsesFormat{
			Type: "json_schema", Name: name, Description: so.Description, Schema: so.Schema, Strict: &so.Strict,
		}}
	case JSONModeObject:
		instruction, err := jsonObjectInstruction(so)
		if err != nil {
			return err
		}
		req.Text = &responsesText{Format: responsesFormat{Type: "json_object"}}
		req.Input = append(req.Input, inputMessage{Role: "system", Content: instruction})
	default:
		return errNoJSONMode(p.jsonMode)
	}
	return nil
}

// appendInput appends the input items m stands for.
func (p *Provider) appendInput(input []any, m *history.Message) ([]any, error) {
	if len(m.Parts) > 0 {
		if m.Role != "user" {
			return nil, errPartsOffUser(m)
		}
		parts, err := partsFromMediaParts(m.Content, m.Parts)
		if err != nil {
			return nil, err
		}
		content := make([]inputPart, len(parts))
		for i, part := range parts {
			if part.ImageURL != nil {
				content[i] = inputPart{Type: "input_image", ImageURL: part.ImageURL.URL}
			} else {
				content[i] = inputPart{Type: "input_text", Text: part.Text}
			}
		}
		return append(input, inputMessage{Role: m.Role, Content: content}), nil
	}
	switch m.Role {
	case "tool":
		return append(input, inputCallOutput{Type: "function_call_output", CallID: m.ToolCallID, Output: m.Content}), nil
	case "assistant":
		if items, ok := p.replayItems(m); ok {
			return append(input, items...), nil
		}
		if m.Content != "" {
			input = append(input, inputMessage{Role: m.Role, Content: m.Content})
		}
		for i := range m.ToolCalls {
			input = append(input, newInputCall(&m.ToolCalls[i], ""))
		}
		return input, nil
	}
	return append(input, inputMessage{Role: m.Role, Content: m.Content}), nil
}

func newInputCall(tc *history.ToolCall, id string) inputCall {
	return inputCall{Type: "function_call", ID: id, CallID: tc.ID, Name: tc.Name, Arguments: tc.Arguments}
}

// open posts req and returns the event stream. A refused request comes back
// as the SDK's error types, which classifyErr reads.
func (c *responsesClient) open(ctx context.Context, req *responsesRequest) (io.ReadCloser, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	if c.key != "" {
		hreq.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.doer.Do(hreq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return nil, &openai.RequestError{HTTPStatus: resp.Status, HTTPStatusCode: resp.StatusCode, Err: err}
	}
	var body openai.ErrorResponse
	if json.Unmarshal(raw, &body) != nil || body.Error == nil {
		return nil, &openai.RequestError{
			HTTPStatus: resp.Status, HTTPStatusCode: resp.StatusCode,
			Err: errors.New("the error response is not an API error"), Body: raw,
		}
	}
	body.Error.HTTPStatus, body.Error.HTTPStatusCode = resp.Status, resp.StatusCode
	return nil, body.Error
}

// maxErrorBody bounds what is read of an error response.
const maxErrorBody = 1 << 20
