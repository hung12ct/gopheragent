// Package openai implements agent.LLMProvider for OpenAI's Responses and Chat
// Completions APIs and any OpenAI-compatible endpoint (Ollama, Groq,
// Together AI, vLLM, ...), plus the OpenAI-backed embedder, vision
// analyzer, and history summary provider.
package openai

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/internal/retryafter"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/sashabaranov/go-openai"
)

// jsonSchemaMarshaler adapts a map[string]any to json.Marshaler so it can be
// handed to openai.ChatCompletionResponseFormatJSONSchema.Schema.
type jsonSchemaMarshaler map[string]any

func (m jsonSchemaMarshaler) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any(m))
}

// Provider implements agent.LLMProvider using the OpenAI Responses or Chat
// Completions API (see WithAPI).
type Provider struct {
	client      *openai.Client
	responses   *responsesClient // set when generating through the Responses API
	api         API
	summary     string
	model       string
	temperature *float64
	topP        *float64
	seed        *int64
	maxTokens   int
	effort      string
	jsonMode    JSONMode
	imageInput  bool
	cfg         clientConfig
}

var _ agent.CapabilityProvider = (*Provider)(nil)

// WithTemperature pins the sampling temperature (0.0–2.0 for OpenAI).
// Use 0 for maximally reproducible classification/extraction turns; unset
// keeps the provider default. An explicit 0 is honored (the SDK's omitempty
// would otherwise drop it and silently revert to the provider default).
func WithTemperature(t float64) Option {
	return providerOptionFunc(func(p *Provider) { p.temperature = &t })
}

// WithTopP pins nucleus sampling. OpenAI recommends adjusting either
// temperature or top_p, not both. Unset keeps the provider default.
func WithTopP(v float64) Option {
	return providerOptionFunc(func(p *Provider) { p.topP = &v })
}

// WithSeed requests best-effort deterministic sampling. Determinism is not
// guaranteed across model versions or backend changes — pair with a pinned
// temperature for the strongest reproducibility OpenAI offers. The Responses
// API has no seed: New refuses this option together with WithAPI(APIResponses),
// and for the models that only that API serves.
func WithSeed(n int64) Option {
	return providerOptionFunc(func(p *Provider) { p.seed = &n })
}

// WithMaxTokens caps the tokens of one reply, reasoning included, so leave a
// model that reasons enough room for both. A reply that reaches the cap comes
// back with agent.ErrLLMTruncated. Unset (or 0) keeps the endpoint's default.
func WithMaxTokens(n int) Option {
	return providerOptionFunc(func(p *Provider) { p.maxTokens = n })
}

// WithReasoningEffort sends reasoning_effort verbatim on every request and
// takes precedence over the agent.ThinkingBudget mapping. Unset (or "") keeps
// the default behavior. The value is not validated: the accepted set ("none",
// "minimal", "low", "medium", "high", "xhigh", "max") differs per model, and
// the API rejects what a model does not support.
//
// On Chat Completions, models that reason by default reject function tools
// unless this is "none". APIResponses takes tools at every effort.
func WithReasoningEffort(effort string) Option {
	return providerOptionFunc(func(p *Provider) { p.effort = effort })
}

// Capabilities reports what this provider's endpoint accepts, as configured.
//
// New reports api.openai.com's features. NewCompat claims nothing until the
// caller declares its endpoint with WithJSONMode / WithImageInput: a
// compatible endpoint implements an unknown subset, and the whole value of
// this signal is that a consumer can reject an unsuitable provider at
// construction — a blanket claim on behalf of every gateway in the ecosystem
// would hand that consumer a confident wrong answer instead.
func (p *Provider) Capabilities() agent.LLMCapabilities {
	return agent.LLMCapabilities{
		ImageInput:       p.imageInput,
		StructuredOutput: p.jsonMode != JSONModeNone,
	}
}

// New creates a wrapper over OpenAI's API.
// Auto-discovers OPENAI_API_KEY from environment if apiKey is empty.
//
// Pass WithBaseURL to target an OpenAI-compatible endpoint instead;
// NewCompat is the same thing with baseURL required rather than optional.
// The environment variable is not read for such an endpoint: the key is
// OpenAI's, and an empty apiKey sends no Authorization header.
func New(apiKey string, model string, opts ...Option) (*Provider, error) {
	if model == "" {
		model = openai.GPT4o
	}
	// jsonMode's zero value is JSONModeSchema, which is what api.openai.com
	// implements; NewCompat prepends overrides for both defaults.
	p := &Provider{model: model, imageInput: true}
	for _, opt := range opts {
		opt.applyProvider(p)
	}
	if p.usesResponses() {
		if p.seed != nil {
			return nil, errors.New("openai: New: the Responses API has no seed: drop WithSeed, or use WithAPI(APIChatCompletions) if the model allows it")
		}
		responses, err := p.cfg.newResponsesClient(apiKey)
		if err != nil {
			return nil, fmt.Errorf("openai: New: %w", err)
		}
		p.responses = responses
		return p, nil
	}
	p.cfg.detectCut = true
	client, err := p.cfg.newClient(apiKey)
	if err != nil {
		return nil, fmt.Errorf("openai: New: %w", err)
	}
	p.client = client
	return p, nil
}

// GenerateStream maps GopherAgent history to OpenAI API format and triggers streaming generation.
func (p *Provider) GenerateStream(ctx context.Context, memory []history.Message, availableTools *tools.Registry, streamChan chan<- agent.StreamEvent) (agent.LLMResult, error) {
	if p.responses != nil {
		return p.generateResponses(ctx, memory, availableTools, streamChan)
	}
	reqMessages := make([]openai.ChatCompletionMessage, 0, len(memory))

	for _, m := range memory {
		msg := openai.ChatCompletionMessage{
			Role:    m.Role,
			Content: m.Content,
		}
		// Multimodal: when Parts is set we must populate MultiContent
		// instead of Content (OpenAI rejects both being set on the same
		// message — see ErrContentFieldsMisused in the SDK).
		//
		// Only user messages may carry media. Parts on any other role are
		// rejected rather than dropped: OpenAI has no multimodal assistant or
		// tool content, so silently sending the text alone would answer from
		// media the model never received.
		if len(m.Parts) > 0 {
			if m.Role != "user" {
				return agent.LLMResult{}, errPartsOffUser(&m)
			}
			multi, err := partsFromMediaParts(m.Content, m.Parts)
			if err != nil {
				return agent.LLMResult{}, err
			}
			msg.Content = ""
			msg.MultiContent = multi
		}
		// tool result: needs ToolCallID
		if m.Role == "tool" && m.ToolCallID != "" {
			msg.ToolCallID = m.ToolCallID
		}
		if m.Role == "assistant" {
			msg.ReasoningContent = p.reasoningFor(m.ProviderMeta)
		}
		// assistant message that invoked tools: needs ToolCalls array
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			for _, tc := range m.ToolCalls {
				msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{
					ID:   tc.ID,
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      tc.Name,
						Arguments: tc.Arguments,
					},
				})
			}
		}
		// gpt-4.1 / gpt-5 reject any message whose `content` field marshals
		// to null with "Invalid value for 'content': expected a string, got
		// null." The Go SDK tags Content with `omitempty`, so empty-string
		// content vanishes from the JSON entirely. Stamp a single space
		// whenever the message has no string content and no multimodal
		// parts — applies to every role (assistant w/ or w/o tool calls,
		// tool results, user, system). Model-level no-op; satisfies the
		// validator. Skipped when MultiContent is populated (multimodal).
		if msg.Content == "" && len(msg.MultiContent) == 0 {
			msg.Content = " "
		}
		reqMessages = append(reqMessages, msg)
	}

	var openaiTools []openai.Tool
	if availableTools != nil {
		for _, t := range availableTools.All() {
			desc := t.Descriptor()
			openaiTools = append(openaiTools, openai.Tool{
				Type: openai.ToolTypeFunction,
				Function: &openai.FunctionDefinition{
					Name:        desc.Name,
					Description: desc.Description,
					Parameters:  functionParameters(desc.Parameters),
				},
			})
		}
	}

	respFormat, reqMessages, err := p.structuredOutputFor(ctx, reqMessages)
	if err != nil {
		return agent.LLMResult{}, err
	}

	req := openai.ChatCompletionRequest{
		Model:          p.model,
		Messages:       reqMessages,
		Tools:          openaiTools,
		ResponseFormat: respFormat,
		Stream:         true,
		StreamOptions: &openai.StreamOptions{
			IncludeUsage: true,
		},
	}
	if len(openaiTools) > 0 && agent.NoToolCallsFromContext(ctx) {
		req.ToolChoice = "none" // tools stay declared so the cached prefix holds
	}
	p.applySampling(&req)
	setMaxTokens(&req, p.endpoint(), p.maxTokens)
	req.ReasoningEffort = p.reasoningEffort(ctx)
	// A failed status response's Retry-After lands in slot and is exposed
	// through the error's RetryAfter() time.Duration method.
	var slot retryafter.Slot
	stream, err := p.client.CreateChatCompletionStream(retryafter.WithSlot(ctx, &slot), req)
	if err != nil {
		return agent.LLMResult{}, fmt.Errorf("openai streaming error: %w", retryafter.Wrap(classifyErr(err), slot.After))
	}
	defer stream.Close()

	streamChan <- agent.Event(agent.ThoughtEvent{Message: "Analyzing with OpenAI..."})

	acc := streamAcc{out: streamChan}
	if err := acc.read(stream); err != nil {
		// What arrived was streamed and billed. Its tool calls are left out:
		// the last one may lack half its arguments.
		return agent.LLMResult{Content: acc.content.String(), Usage: acc.usage}, err
	}
	result := agent.LLMResult{
		Content:      acc.content.String(),
		ToolCalls:    pendingToolCalls(acc.calls),
		Usage:        acc.usage,
		ProviderMeta: p.encodeReasoning(acc.reasoning.String()),
	}
	if acc.refused {
		// The API ends a refusal with a plain "stop".
		return result, &agent.IncompleteResponseError{Provider: "openai", Reason: "refusal", Kind: agent.IncompleteBlocked}
	}
	// A response cut by the token cap or stopped by a content filter is a
	// prefix, not an answer. Returning it as a success is what turns a
	// truncation into a decode error several layers up, naming the
	// caller's schema instead of the real cause. The partial rides on the
	// result so a host can still show what arrived.
	if err := finishReasonErr(acc.finish); err != nil {
		if acc.finish == openai.FinishReasonLength {
			streamChan <- agent.LimitExhaustedStreamEvent(agent.LimitKindProviderMaxTokens, p.maxTokens, acc.usage.CompletionTokens)
		}
		return result, err
	}
	return result, nil
}

// errPartsOffUser reports media on a message that cannot carry it.
func errPartsOffUser(m *history.Message) error {
	return fmt.Errorf("openai: %w: %s message carries %d media parts, which this API accepts only on user messages",
		agent.ErrUnrenderablePart, m.Role, len(m.Parts))
}

// toolCallAccum gathers one streamed tool call; OpenAI splits a call's
// fields across chunks.
type toolCallAccum struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

// pendingToolCalls returns the accumulated calls in stream index order, calls
// sharing an index in order of arrival.
// Arguments that are empty or whitespace-only (some compatible servers send
// "" for a call without parameters) become "{}", so history stores a value
// every provider can decode.
//
// Some compatible servers (Ollama and vLLM builds among them) also send an
// empty or repeated id within one turn. Results are paired with calls by id,
// so such a call gets a fresh one here; otherwise two calls would share one
// result and the unanswered twin would fail the next request.
func pendingToolCalls(acc []*toolCallAccum) []agent.PendingToolCall {
	if len(acc) == 0 {
		return nil
	}
	slices.SortStableFunc(acc, func(a, b *toolCallAccum) int { return cmp.Compare(a.index, b.index) })
	calls := make([]agent.PendingToolCall, 0, len(acc))
	for _, tc := range acc {
		args := tc.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		id := tc.id
		if id == "" || slices.ContainsFunc(calls, func(c agent.PendingToolCall) bool { return c.ID == id }) {
			id = newCallID()
		}
		calls = append(calls, agent.PendingToolCall{ID: id, Name: tc.name, ArgsJSON: args})
	}
	return calls
}

// newCallID makes up an ID for a call the server sent without a usable one.
func newCallID() string { return "call_" + strconv.FormatUint(rand.Uint64(), 36) }

// applySampling stamps the configured temperature/top_p/seed onto req.
func (p *Provider) applySampling(req *openai.ChatCompletionRequest) {
	if p.temperature != nil {
		req.Temperature = nonZeroFloat32(*p.temperature)
	}
	if p.topP != nil {
		req.TopP = nonZeroFloat32(*p.topP)
	}
	if p.seed != nil {
		seed := int(*p.seed)
		req.Seed = &seed
	}
}

// setMaxTokens caps the reply in the field endpoint reads. OpenAI's newer
// models refuse max_tokens; most compatible servers know nothing else. The
// SDK refuses it for the reasoning models too, on any endpoint, by the names
// listed here.
func setMaxTokens(req *openai.ChatCompletionRequest, endpoint string, n int) {
	reasons := slices.ContainsFunc([]string{"o1", "o3", "o4", "gpt-5"}, func(prefix string) bool {
		return strings.HasPrefix(req.Model, prefix)
	})
	if reasons || isOpenAIEndpoint(endpoint) {
		req.MaxCompletionTokens = n
		return
	}
	req.MaxTokens = n
}

// nonZeroFloat32 maps an explicit 0 to the smallest positive float32. The
// SDK tags Temperature/TopP with omitempty, so a literal 0 vanishes from
// the JSON and the API silently applies its default (1.0) — the epsilon is
// sampling-equivalent to 0 and survives serialization.
func nonZeroFloat32(v float64) float32 {
	if v == 0 {
		return math.SmallestNonzeroFloat32
	}
	return float32(v)
}

// reasoningEffort returns the reasoning_effort for one request: the
// WithReasoningEffort value when set, otherwise the ThinkingBudget mapping.
// An empty result omits the field.
func (p *Provider) reasoningEffort(ctx context.Context) string {
	if p.effort != "" {
		return p.effort
	}
	return reasoningEffortFor(p.model, agent.ThinkingBudgetFromContext(ctx))
}

// reasoningEffortFor maps a generic ThinkingBudget token count to the
// reasoning_effort string the OpenAI chat API understands.
//
// Only reasoning-capable models receive the field: OpenAI rejects
// reasoning_effort on stock chat models like gpt-4o. The allow-list uses a
// prefix match on names that begin with "o1", "o3", "o4", or carry an
// explicit "reasoning" tag — anything else returns an empty string and the
// caller omits the field entirely.
//
// Thresholds are intentionally coarse: the API exposes only four steps
// ("minimal"/"low"/"medium"/"high"), so a token count is a better UX than
// asking callers to memorize magic strings.
func reasoningEffortFor(model string, budget int) string {
	if budget <= 0 {
		return ""
	}
	m := strings.ToLower(model)
	reasoning := strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4") ||
		strings.Contains(m, "reasoning")
	if !reasoning {
		return ""
	}
	return effortForBudget(budget)
}

// effortForBudget maps a thinking budget to an effort level, "" for none.
func effortForBudget(budget int) string {
	switch {
	case budget <= 0:
		return ""
	case budget <= 2048:
		return "low"
	case budget <= 8192:
		return "medium"
	default:
		return "high"
	}
}

// partsFromMediaParts converts GopherAgent's provider-neutral MediaPart
// slice into OpenAI's MultiContent representation. A leading text fragment
// derived from Content (when non-empty) keeps captions attached to images.
//
// For image parts, raw Data is folded into a data: URI — OpenAI accepts both
// https URLs and data: URIs interchangeably for image_url.
//
// Any part this adapter cannot render fails the whole message with
// agent.ErrUnrenderablePart rather than being skipped; see that error's doc
// for why silence is the worse outcome. Empty text parts are the one
// exception — they carry nothing to lose.
func partsFromMediaParts(caption string, parts []history.MediaPart) ([]openai.ChatMessagePart, error) {
	out := make([]openai.ChatMessagePart, 0, len(parts)+1)
	if caption != "" {
		out = append(out, openai.ChatMessagePart{
			Type: openai.ChatMessagePartTypeText,
			Text: caption,
		})
	}
	for i, p := range parts {
		switch p.Type {
		case history.PartText:
			if p.Text == "" {
				continue
			}
			out = append(out, openai.ChatMessagePart{
				Type: openai.ChatMessagePartTypeText,
				Text: p.Text,
			})
		case history.PartImage:
			url := p.URL
			if url == "" && len(p.Data) > 0 {
				mime := p.MIME
				if mime == "" {
					mime = history.SniffImageMIME(p.Data)
				}
				url = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(p.Data)
			}
			if url == "" {
				return nil, fmt.Errorf("openai: %w: part %d is an image with neither URL nor Data", agent.ErrUnrenderablePart, i)
			}
			out = append(out, openai.ChatMessagePart{
				Type:     openai.ChatMessagePartTypeImageURL,
				ImageURL: &openai.ChatMessageImageURL{URL: url},
			})
		default:
			return nil, fmt.Errorf("openai: %w: part %d has unsupported type %q", agent.ErrUnrenderablePart, i, p.Type)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("openai: %w: %d parts produced no renderable content", agent.ErrUnrenderablePart, len(parts))
	}
	return out, nil
}

// functionParameters returns the wire form of a tool's parameter schema.
// A non-empty Raw is forwarded as-is (no parse); otherwise the schema is
// built from Type/Properties/Required.
func functionParameters(s tools.ToolSchema) any {
	if len(s.Raw) > 0 {
		return s.Raw
	}
	// OpenAI requires "required" to be an array, never null.
	required := s.Required
	if required == nil {
		required = []string{}
	}
	// The same goes for "properties", an object even for a tool without any.
	properties := s.Properties
	if properties == nil {
		properties = map[string]any{}
	}
	return map[string]any{
		"type":       s.Type,
		"properties": properties,
		"required":   required,
	}
}
