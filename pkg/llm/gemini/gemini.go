// Package gemini implements agent.LLMProvider for Google Gemini — both
// the public Gemini API and Vertex AI — plus the Gemini-backed embedder
// and multimodal media analyzer.
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"google.golang.org/genai"
)

// Provider implements agent.LLMProvider using Google Gemini native SDK.
type Provider struct {
	client      *genai.Client
	model       string
	temperature *float64
	topP        *float64
	seed        *int64
}

var _ agent.CapabilityProvider = (*Provider)(nil)

// Capabilities reports features implemented by the Gemini adapter.
func (*Provider) Capabilities() agent.LLMCapabilities {
	return agent.LLMCapabilities{ImageInput: true, StructuredOutput: true}
}

// Option configures a Provider at construction.
type Option func(*Provider)

// WithTemperature pins the sampling temperature (0.0–2.0 for Gemini).
// Use 0 for maximally reproducible classification/extraction turns; unset
// keeps the provider default.
func WithTemperature(t float64) Option {
	return func(p *Provider) { p.temperature = &t }
}

// WithTopP pins nucleus sampling. Unset keeps the provider default.
func WithTopP(v float64) Option {
	return func(p *Provider) { p.topP = &v }
}

// WithSeed requests best-effort deterministic sampling. Gemini accepts a
// 32-bit seed; values outside int32 range are truncated. Determinism is
// not guaranteed across model versions — pair with a pinned temperature
// for the strongest reproducibility Gemini offers.
func WithSeed(n int64) Option {
	return func(p *Provider) { p.seed = &n }
}

// defaultModel is the model every constructor in this package uses when
// given "". gemini-2.5-flash is rejected with a 404 for API keys created after
// its retirement, so a fresh signup would fail on its first call.
const defaultModel = "gemini-3.8-flash"

// New creates a wrapper over Google Gemini's API. Empty model defaults to
// "gemini-3.8-flash".
func New(apiKey string, model string, opts ...Option) (*Provider, error) {
	if apiKey == "" {
		apiKey = os.Getenv("GEMINI_API_KEY")
	}
	if apiKey == "" {
		return nil, errors.New("GEMINI_API_KEY is not set in environment")
	}
	if model == "" {
		model = defaultModel
	}

	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey: apiKey,
	})
	if err != nil {
		return nil, fmt.Errorf("gemini: create client: %w", err)
	}

	p := &Provider{
		client: client,
		model:  model,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

// GenerateStream maps GopherAgent history to Gemini API format and triggers streaming generation.
func (p *Provider) GenerateStream(ctx context.Context, memory []history.Message, availableTools *tools.Registry, streamChan chan<- agent.StreamEvent) (agent.LLMResult, error) {
	contents, systemInstruction, err := buildContents(memory)
	if err != nil {
		return agent.LLMResult{}, err
	}

	config := &genai.GenerateContentConfig{
		SystemInstruction: systemInstruction,
	}
	p.applySampling(config)
	p.applyThinking(ctx, config)

	applyStructuredOutput(config, agent.StructuredOutputFromContext(ctx))

	if availableTools != nil {
		var geminiTools []*genai.Tool
		var funcDecls []*genai.FunctionDeclaration
		for _, t := range availableTools.All() {
			funcDecls = append(funcDecls, functionDeclaration(t.Descriptor()))
		}
		if len(funcDecls) > 0 {
			geminiTools = append(geminiTools, &genai.Tool{
				FunctionDeclarations: funcDecls,
			})
			config.Tools = geminiTools
			if agent.NoToolCallsFromContext(ctx) {
				// Tools stay declared so the cached prefix holds.
				config.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone}}
			}
		}
	}

	iter := p.client.Models.GenerateContentStream(ctx, p.model, contents, config)

	streamChan <- agent.Event(agent.ThoughtEvent{Message: "Analyzing with Gemini..."})

	acc := streamAcc{out: streamChan}
	for resp, err := range iter {
		if err != nil {
			return agent.LLMResult{}, classifyErr(err)
		}
		acc.add(resp)
	}

	result := agent.LLMResult{
		Content:   acc.content.String(),
		ToolCalls: acc.calls,
		Usage:     acc.usage,
	}
	if err := acc.err(); err != nil {
		if acc.finish == genai.FinishReasonMaxTokens {
			streamChan <- agent.LimitExhaustedStreamEvent(agent.LimitKindProviderMaxTokens, 0, acc.usage.CompletionTokens)
		}
		return result, err
	}
	return result, nil
}

// streamAcc accumulates one streamed response.
type streamAcc struct {
	out     chan<- agent.StreamEvent
	content strings.Builder
	calls   []agent.PendingToolCall
	usage   agent.TokenUsage
	finish  genai.FinishReason
	blocked genai.BlockedReason
}

// add folds one chunk into the accumulator, streaming its text as it goes.
func (a *streamAcc) add(resp *genai.GenerateContentResponse) {
	if resp == nil {
		return
	}
	if resp.UsageMetadata != nil {
		a.usage = usageFrom(resp.UsageMetadata)
	}
	// A blocked prompt is reported here, with no candidates at all.
	if fb := resp.PromptFeedback; fb != nil && fb.BlockReason != "" {
		a.blocked = fb.BlockReason
	}
	if len(resp.Candidates) == 0 {
		return
	}
	// Read the reason before the Content guard below: a stream stopped
	// by a content filter carries the reason on a candidate whose
	// Content is nil, so skipping early would drop the only signal.
	if r := resp.Candidates[0].FinishReason; r != "" {
		a.finish = r
	}
	if resp.Candidates[0].Content == nil {
		return
	}
	for _, part := range resp.Candidates[0].Content.Parts {
		if part.Thought {
			// A thought summary is reasoning, not answer text.
			if part.Text != "" {
				a.out <- agent.Event(agent.ThoughtEvent{Message: part.Text})
			}
			continue
		}
		if part.Text != "" {
			a.content.WriteString(part.Text)
			a.out <- agent.Event(agent.ContentEvent{Text: part.Text})
		}
		if part.FunctionCall != nil {
			a.calls = append(a.calls, agent.PendingToolCall{
				ID:           pendingCallID(part.FunctionCall, a.calls),
				Name:         part.FunctionCall.Name,
				ArgsJSON:     argsJSON(part.FunctionCall.Args),
				ProviderMeta: part.ThoughtSignature,
			})
		}
	}
}

// err reports a response that is not a complete answer. A non-STOP finish
// reason means the accumulated text is a prefix: returning it as a success
// is what turns a truncation into a decode error several layers up, naming
// the caller's schema instead of the real cause. The partial rides on the
// result for adopters that want to show what arrived.
//
// A blocked prompt streams no candidates, only promptFeedback, so it would
// otherwise end as an empty success. A stream that produced nothing and
// never reported a finish reason was cut short; one that produced output
// without a reason is kept as a clean stop, as some endpoints send no
// reason on single-chunk responses.
func (a *streamAcc) err() error {
	if a.blocked != "" {
		return &agent.IncompleteResponseError{Provider: "gemini", Reason: "prompt blocked: " + string(a.blocked), Kind: agent.IncompleteBlocked}
	}
	if a.finish == "" && a.content.Len() == 0 && len(a.calls) == 0 {
		return &agent.IncompleteResponseError{Provider: "gemini", Reason: "stream ended without a finish reason", Kind: agent.IncompleteOther}
	}
	return finishReasonErr(a.finish)
}

// usageFrom maps Gemini's usage metadata. Thought tokens are billed as
// output and tool-use prompt tokens as input, but the API reports each
// apart from candidatesTokenCount and promptTokenCount, so both are added
// back: leaving them out under-reports cost and budget use, most of all on
// models that think by default.
func usageFrom(m *genai.GenerateContentResponseUsageMetadata) agent.TokenUsage {
	return agent.TokenUsage{
		PromptTokens:     int(m.PromptTokenCount + m.ToolUsePromptTokenCount),
		CompletionTokens: int(m.CandidatesTokenCount + m.ThoughtsTokenCount),
		TotalTokens:      int(m.TotalTokenCount),
		// promptTokenCount already includes the cached part.
		CacheReadTokens: int(m.CachedContentTokenCount),
	}
}

// argsJSON encodes a call's arguments. A call without arguments has a nil
// map, which encodes as "null"; schema validation rejects that as a
// non-object, so it is sent on as an empty object.
func argsJSON(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// skipThoughtSignature is the placeholder Gemini accepts in place of a real
// thought signature. It switches off signature validation for that call.
var skipThoughtSignature = []byte("skip_thought_signature_validator")

// buildContents converts history into Gemini contents and the system
// instruction.
//
// System messages before the conversation starts join the system
// instruction, each as its own part, in order. A system message after it
// (a soft-landing nudge, a host's mid-run note) stays in place as user text
// wrapped in <system> tags: hoisting it would move it before the turns it
// follows and change the system instruction, the head of the implicit-cache
// prefix. Consecutive contents of one role are merged, so a round's
// function responses (and a note that follows them) go out as one user
// turn, as the API documents for parallel calls.
func buildContents(memory []history.Message) ([]*genai.Content, *genai.Content, error) {
	var contents []*genai.Content
	var systemInstruction *genai.Content
	var callNames map[string]string // call ID -> tool name, for FunctionResponse.Name

	for _, m := range memory {
		// Only user messages render media. Parts on any other role are
		// rejected rather than dropped: the branches below read Content
		// alone, so passing them through would answer from media the model
		// never received.
		if len(m.Parts) > 0 && m.Role != "user" {
			return nil, nil, fmt.Errorf("gemini: %w: %s message carries %d media parts, which this API accepts only on user messages",
				agent.ErrUnrenderablePart, m.Role, len(m.Parts))
		}
		var role string
		var parts []*genai.Part
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) == "" {
				continue // as Anthropic drops it: an empty instruction says nothing
			}
			if len(contents) == 0 {
				if systemInstruction == nil {
					systemInstruction = &genai.Content{}
				}
				systemInstruction.Parts = append(systemInstruction.Parts, &genai.Part{Text: m.Content})
				continue
			}
			role = "user"
			parts = append(parts, &genai.Part{Text: "<system>\n" + m.Content + "\n</system>"})
		case "user":
			role = "user"
			if len(m.Parts) > 0 {
				rendered, err := partsFromMediaParts(m.Content, m.Parts)
				if err != nil {
					return nil, nil, err
				}
				parts = append(parts, rendered...)
			} else {
				parts = append(parts, &genai.Part{Text: m.Content})
			}
		case "assistant":
			role = "model"
			parts = modelParts(m, &callNames)
		case "tool":
			role = "user" // Tool responses are sent as 'user' role with FunctionResponse part
			parts = append(parts, functionResponsePart(m, callNames))
		}
		if role == "" || len(parts) == 0 {
			continue
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			continue
		}
		contents = append(contents, &genai.Content{Role: role, Parts: parts})
	}
	return contents, systemInstruction, nil
}

// modelParts renders an assistant message: its text, then one FunctionCall
// part per tool call, recording each call's tool name in callNames.
func modelParts(m history.Message, callNames *map[string]string) []*genai.Part {
	var parts []*genai.Part
	if m.Content != "" {
		parts = append(parts, &genai.Part{Text: m.Content})
	}
	for i, tc := range m.ToolCalls {
		if *callNames == nil {
			*callNames = make(map[string]string, len(m.ToolCalls))
		}
		(*callNames)[tc.ID] = tc.Name
		var argsMap map[string]any
		if tc.Arguments != "" {
			_ = json.Unmarshal([]byte(tc.Arguments), &argsMap)
		}
		parts = append(parts, &genai.Part{
			FunctionCall:     &genai.FunctionCall{ID: modelCallID(tc.ID, tc.Name), Name: tc.Name, Args: argsMap},
			ThoughtSignature: thoughtSignatureFor(tc, i),
		})
	}
	return parts
}

// functionResponsePart renders a tool result, structured when its content
// is a JSON object and wrapped as {"result": text} otherwise. A failed call
// goes under "error", the key Google documents for one, so the model does
// not read the failure text as the tool's answer.
func functionResponsePart(m history.Message, callNames map[string]string) *genai.Part {
	var resultObj map[string]any
	switch {
	case m.IsError:
		var detail any = m.Content
		_ = json.Unmarshal([]byte(m.Content), &detail) // structured detail when it parses
		resultObj = map[string]any{"error": detail}
	case json.Unmarshal([]byte(m.Content), &resultObj) != nil:
		resultObj = map[string]any{"result": m.Content}
	}
	name := functionResponseName(callNames, m.ToolCallID)
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{
		ID:       modelCallID(m.ToolCallID, name),
		Name:     name,
		Response: resultObj,
	}}
}

// thoughtSignatureFor returns the signature to replay with a function call.
// Gemini signs the first call of each model turn and rejects the request
// when that signature is missing, so a call that never had one (history
// written by another provider, or before signatures were stored) gets the
// placeholder. Later calls in the same turn are unsigned by design.
func thoughtSignatureFor(tc history.ToolCall, index int) []byte {
	if len(tc.ProviderMeta) > 0 {
		return tc.ProviderMeta
	}
	if index == 0 {
		return skipThoughtSignature
	}
	return nil
}

// pendingCallID returns a call ID unique within one response. Most Gemini
// models return no ID, and the loop keys tool results by ID, so parallel
// calls of one tool sharing the bare name would overwrite each other's
// results. The first call of a tool keeps the bare name, which is what
// sessions recorded before this scheme carry.
func pendingCallID(fc *genai.FunctionCall, prior []agent.PendingToolCall) string {
	if fc.ID != "" {
		return fc.ID
	}
	n := 0
	for _, c := range prior {
		if c.Name == fc.Name {
			n++
		}
	}
	if n == 0 {
		return fc.Name
	}
	return fc.Name + "#" + strconv.Itoa(n+1)
}

// modelCallID returns the call ID to send back to Gemini, or "" for one
// pendingCallID made up because the model gave none (the bare tool name, or
// name#n). Echoing an ID the model gave lets it pair parallel calls of one
// tool by ID instead of by order; sending a made-up one would name a call
// the model never issued.
func modelCallID(id, name string) string {
	if id == name || strings.HasPrefix(id, name+"#") {
		return ""
	}
	return id
}

// functionResponseName returns the tool name a reply answers. Gemini pairs
// a FunctionResponse with its call by name, while tool messages carry only
// the call ID, so the name comes from the assistant turn that issued the
// call. An ID with no recorded call is returned as is: older sessions used
// the tool name as the ID.
func functionResponseName(callNames map[string]string, callID string) string {
	if name, ok := callNames[callID]; ok {
		return name
	}
	return callID
}

// maxThinkingBudget caps the token budget sent to Gemini 2.x, the highest
// value every 2.5 model accepts.
const maxThinkingBudget = 24576

// applyThinking sends the loop's thinking budget, which the request would
// otherwise ignore. Gemini 3 takes a thinking level and 2.x a token budget,
// so the budget maps to a level on the newer models, on the same steps the
// other providers use. Thought summaries are asked for too and streamed as
// ThoughtEvents. No budget leaves the model's default.
func (p *Provider) applyThinking(ctx context.Context, config *genai.GenerateContentConfig) {
	budget := agent.ThinkingBudgetFromContext(ctx)
	if budget <= 0 {
		return
	}
	tc := &genai.ThinkingConfig{IncludeThoughts: true}
	if strings.Contains(p.model, "gemini-2") {
		tc.ThinkingBudget = genai.Ptr(int32(min(budget, maxThinkingBudget)))
	} else {
		tc.ThinkingLevel = thinkingLevelFor(budget)
	}
	config.ThinkingConfig = tc
}

// thinkingLevelFor maps a token budget to a Gemini 3 thinking level.
func thinkingLevelFor(budget int) genai.ThinkingLevel {
	switch {
	case budget <= 2048:
		return genai.ThinkingLevelLow
	case budget <= 8192:
		return genai.ThinkingLevelMedium
	default:
		return genai.ThinkingLevelHigh
	}
}

func (p *Provider) applySampling(config *genai.GenerateContentConfig) {
	if p.temperature != nil {
		config.Temperature = genai.Ptr(float32(*p.temperature))
	}
	if p.topP != nil {
		config.TopP = genai.Ptr(float32(*p.topP))
	}
	if p.seed != nil {
		config.Seed = genai.Ptr(int32(*p.seed))
	}
}

// partsFromMediaParts converts MediaParts into Gemini's native Part
// slice. Inline raw bytes become InlineData blobs; URLs become FileData
// entries (Gemini Files API / Cloud Storage URIs, or plain https for
// gemini-2.5-flash and newer).
//
// A non-empty caption is prepended as a text part so prompts travel
// alongside the media. An empty MIME is sniffed from Data (image/png for a URL).
//
// A part this adapter cannot render fails the whole message with
// agent.ErrUnrenderablePart rather than being skipped; see that error's doc
// for why silence is the worse outcome. Empty text parts are the one
// exception — they carry nothing to lose.
func partsFromMediaParts(caption string, parts []history.MediaPart) ([]*genai.Part, error) {
	out := make([]*genai.Part, 0, len(parts)+1)
	if caption != "" {
		out = append(out, &genai.Part{Text: caption})
	}
	for i, p := range parts {
		switch p.Type {
		case history.PartText:
			if p.Text == "" {
				continue
			}
			out = append(out, &genai.Part{Text: p.Text})
		case history.PartImage:
			mime := p.MIME
			if mime == "" {
				mime = history.SniffImageMIME(p.Data)
			}
			switch {
			case len(p.Data) > 0:
				out = append(out, &genai.Part{
					InlineData: &genai.Blob{MIMEType: mime, Data: p.Data},
				})
			case p.URL != "":
				out = append(out, &genai.Part{
					FileData: &genai.FileData{FileURI: p.URL, MIMEType: mime},
				})
			default:
				return nil, fmt.Errorf("gemini: %w: part %d is an image with neither URL nor Data", agent.ErrUnrenderablePart, i)
			}
		default:
			return nil, fmt.Errorf("gemini: %w: part %d has unsupported type %q", agent.ErrUnrenderablePart, i, p.Type)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gemini: %w: %d parts produced no renderable content", agent.ErrUnrenderablePart, len(parts))
	}
	return out, nil
}

// applyStructuredOutput translates the ctx-carried StructuredOutput
// request to Gemini's native response_mime_type + response_json_schema
// fields. Nil so is a no-op (default path, wire semantics unchanged).
// Name/Description/Strict have no analog on Gemini — the API exposes no
// schema-name field and enforces the schema unconditionally.
func applyStructuredOutput(config *genai.GenerateContentConfig, so *agent.StructuredOutput) {
	if so == nil || len(so.Schema) == 0 {
		return
	}
	config.ResponseMIMEType = "application/json"
	config.ResponseJsonSchema = so.Schema
}

// mapRegistrySchemaToGeminiSchema converts a tool's JSON-Schema parameters
// into Gemini's *genai.Schema. Gemini strict-validates the schema, so we must
// forward array items, nested object properties / required, and enums — not
// just type and description.
func mapRegistrySchemaToGeminiSchema(s tools.ToolSchema) *genai.Schema {
	if s.Type == "" {
		return nil
	}
	schema := &genai.Schema{Type: jsonTypeToGeminiType(s.Type)}
	if s.Properties != nil {
		schema.Properties = make(map[string]*genai.Schema, len(s.Properties))
		for k, v := range s.Properties {
			vMap, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if child := propMapToGeminiSchema(vMap); child != nil {
				schema.Properties[k] = child
			}
		}
	}
	schema.Required = keepMapped(s.Required, schema.Properties)
	return schema
}

// propMapToGeminiSchema recursively maps a single JSON-Schema property
// fragment to *genai.Schema. Handles array items, nested object properties,
// required lists, and enums in both []string and []any forms.
func propMapToGeminiSchema(vMap map[string]any) *genai.Schema {
	typeStr, _ := vMap["type"].(string)
	if typeStr == "" {
		return nil
	}
	out := &genai.Schema{Type: jsonTypeToGeminiType(typeStr)}
	if d, ok := vMap["description"].(string); ok {
		out.Description = d
	}
	if items, ok := vMap["items"].(map[string]any); ok {
		out.Items = propMapToGeminiSchema(items)
	}
	if props, ok := vMap["properties"].(map[string]any); ok {
		out.Properties = make(map[string]*genai.Schema, len(props))
		for pk, pv := range props {
			pvMap, ok := pv.(map[string]any)
			if !ok {
				continue
			}
			if child := propMapToGeminiSchema(pvMap); child != nil {
				out.Properties[pk] = child
			}
		}
	}
	out.Required = keepMapped(stringSliceFromAny(vMap["required"]), out.Properties)
	out.Enum = stringSliceFromAny(vMap["enum"])
	return out
}

// keepMapped filters required down to names that survived mapping. The
// mapper drops properties without a string type, and Gemini rejects a
// required entry with no matching property. Returns nil when none remain.
func keepMapped(req []string, props map[string]*genai.Schema) []string {
	var out []string
	for _, name := range req {
		if _, ok := props[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

func jsonTypeToGeminiType(t string) genai.Type {
	switch t {
	case "string":
		return genai.TypeString
	case "integer":
		return genai.TypeInteger
	case "number":
		return genai.TypeNumber
	case "boolean":
		return genai.TypeBoolean
	case "array":
		return genai.TypeArray
	case "object":
		return genai.TypeObject
	}
	return genai.TypeObject
}

// stringSliceFromAny accepts []string (the canonical SchemaFor output) or
// []any (hand-built schemas) and returns the strings; nil otherwise.
func stringSliceFromAny(v any) []string {
	switch x := v.(type) {
	case []string:
		if len(x) == 0 {
			return nil
		}
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// functionDeclaration converts a tool descriptor to its Gemini declaration.
// A non-empty Raw is forwarded as ParametersJsonSchema (mutually exclusive
// with Parameters, so Parameters stays nil); otherwise the schema is mapped
// to genai.Schema. The SDK round-trips the request through a map, so key
// order is not preserved. Vertex shares this Provider and the SDK's Vertex
// converter forwards ParametersJsonSchema as well.
func functionDeclaration(desc tools.ToolDescriptor) *genai.FunctionDeclaration {
	fd := &genai.FunctionDeclaration{
		Name:        desc.Name,
		Description: desc.Description,
	}
	if len(desc.Parameters.Raw) > 0 {
		fd.ParametersJsonSchema = desc.Parameters.Raw
	} else {
		fd.Parameters = mapRegistrySchemaToGeminiSchema(desc.Parameters)
	}
	return fd
}
