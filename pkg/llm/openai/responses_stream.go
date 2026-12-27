package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

const (
	// maxResponsesEvent bounds one event. The last one repeats the whole
	// response.
	maxResponsesEvent = 32 << 20
	// itemBreak separates the texts of two output messages in one answer.
	itemBreak = "\n\n"
)

// responsesEvent is the part of a stream event this adapter reads. Each type
// fills in a few of the fields.
type responsesEvent struct {
	Type         string          `json:"type"`
	Delta        optionalText    `json:"delta"`
	OutputIndex  int             `json:"output_index"`
	SummaryIndex int             `json:"summary_index"`
	Item         json.RawMessage `json:"item"`
	Response     json.RawMessage `json:"response"`
	Error        json.RawMessage `json:"error"`
}

// outputItem is the part of an output item this adapter reads.
type outputItem struct {
	Type             string       `json:"type"`
	ID               string       `json:"id"`
	CallID           string       `json:"call_id"`
	Name             string       `json:"name"`
	Arguments        string       `json:"arguments"`
	Phase            optionalText `json:"phase"`
	Status           optionalText `json:"status"`
	EncryptedContent optionalText `json:"encrypted_content"`
}

// endedResponse is the part of the finished response this adapter reads.
type endedResponse struct {
	Usage *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
		InputDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error json.RawMessage `json:"error"`
}

// responsesAcc accumulates one streamed response and forwards its events.
type responsesAcc struct {
	out        chan<- agent.StreamEvent
	structured bool // the caller wants JSON, so only the answer itself is content
	content    strings.Builder
	calls      []agent.PendingToolCall
	usage      agent.TokenUsage

	// items is what replaying the turn needs; lost is set when some of it
	// cannot be sent back.
	items []storedItem
	lost  bool

	textItem    int // output index + 1 of the message being streamed; 0 before any
	textStart   int // where its text starts in content
	thoughtPart [2]int
	thinking    bool
	comment     bool            // the message being streamed is a remark beside a structured answer
	remark      strings.Builder // its text, which content lacks
	openCall    bool            // a tool call started and has not finished

	ended      bool
	incomplete string // why the response stopped early, if it did
	refused    bool
}

// read consumes the stream up to the event that ends the response. A nil
// return means that event arrived and was not a failure.
func (a *responsesAcc) read(body io.Reader) error {
	lines := bufio.NewScanner(body)
	lines.Buffer(make([]byte, 0, 64<<10), maxResponsesEvent)
	for !a.ended && lines.Scan() {
		// Each event is one data line, and repeats its name as its type.
		data, ok := bytes.CutPrefix(lines.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		if data = bytes.TrimSpace(data); len(data) == 0 || string(data) == "[DONE]" {
			continue
		}
		if err := a.event(data); err != nil {
			return err
		}
	}
	if a.ended {
		return nil
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("openai chunk read error: %w", err)
	}
	return fmt.Errorf("openai: stream ended before the response was complete: %w", io.ErrUnexpectedEOF)
}

func (a *responsesAcc) event(data []byte) error {
	var ev responsesEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return fmt.Errorf("openai: decode event: %w", err)
	}
	switch ev.Type {
	case "response.output_item.added":
		return a.itemAdded(ev.Item)
	case "response.output_text.delta":
		if a.comment {
			a.remark.WriteString(string(ev.Delta))
			a.addThought(&ev)
			return nil
		}
		a.addText(&ev)
	case "response.refusal.delta":
		// What the model says instead of an answer; the user should see it.
		a.refused = true
		a.addText(&ev)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		a.addThought(&ev)
	case "response.output_item.done":
		return a.itemDone(ev.Item)
	case "response.completed", "response.incomplete", "response.failed":
		return a.end(&ev)
	case "error":
		// Documented flat; some versions nest it.
		raw := ev.Error
		if len(raw) == 0 || string(raw) == "null" {
			raw = data
		}
		return midStreamErr(raw)
	}
	return nil // progress events, and types newer than this adapter
}

func (a *responsesAcc) itemAdded(raw json.RawMessage) error {
	item, err := decodeItem(raw)
	if err != nil {
		return err
	}
	a.openCall = item.Type == "function_call"
	a.comment = a.structured && item.Type == "message" && item.Phase == "commentary"
	a.remark.Reset()
	return nil
}

func (a *responsesAcc) addText(ev *responsesEvent) {
	if ev.Delta == "" {
		return
	}
	text := string(ev.Delta)
	if a.textItem != ev.OutputIndex+1 {
		if a.content.Len() > 0 {
			a.content.WriteString(itemBreak)
			a.out <- agent.Event(agent.ContentEvent{Text: itemBreak})
		}
		a.textItem, a.textStart = ev.OutputIndex+1, a.content.Len()
	}
	a.content.WriteString(text)
	a.out <- agent.Event(agent.ContentEvent{Text: text})
}

func (a *responsesAcc) addThought(ev *responsesEvent) {
	if ev.Delta == "" {
		return
	}
	text := string(ev.Delta)
	part := [2]int{ev.OutputIndex, ev.SummaryIndex}
	if a.thinking && part != a.thoughtPart {
		text = itemBreak + text
	}
	a.thinking, a.thoughtPart = true, part
	a.out <- agent.Event(agent.ThoughtEvent{Message: text})
}

// itemDone takes a finished output item. A tool call is announced at once, so
// the loop can start a safe one while the response streams on.
func (a *responsesAcc) itemDone(raw json.RawMessage) error {
	item, err := decodeItem(raw)
	if err != nil {
		return err
	}
	switch item.Type {
	case "reasoning":
		// Without its content the item is an ID that means nothing to a
		// server that stored nothing, and what follows is refused without it.
		a.lost = a.lost || item.EncryptedContent == ""
		a.items = append(a.items, storedItem{Type: item.Type, Item: raw})
	case "message":
		if a.comment {
			a.comment = false
			if a.remark.Len() > 0 {
				a.items = append(a.items, storedItem{Type: item.Type, ID: item.ID, Phase: string(item.Phase), Text: a.remark.String()})
			}
			return nil
		}
		if n := a.content.Len() - a.textStart; a.textItem > 0 && n > 0 {
			a.items = append(a.items, storedItem{Type: item.Type, ID: item.ID, Phase: string(item.Phase), Len: n})
			a.textStart = a.content.Len()
		}
	case "function_call":
		if item.Status == "incomplete" {
			return nil // the token cap fell inside it: still open
		}
		a.openCall = false
		call := agent.PendingToolCall{ID: item.CallID, Name: item.Name, ArgsJSON: item.Arguments}
		if strings.TrimSpace(call.ArgsJSON) == "" {
			call.ArgsJSON = "{}"
		}
		if call.ID == "" {
			call.ID, a.lost = newCallID(), true
		}
		a.calls = append(a.calls, call)
		a.items = append(a.items, storedItem{Type: item.Type, ID: item.ID, CallID: call.ID})
		if json.Valid([]byte(call.ArgsJSON)) {
			a.out <- agent.Event(agent.ToolCallReadyEvent{ID: call.ID, Name: call.Name, ArgsJSON: call.ArgsJSON})
		}
	}
	return nil
}

func (a *responsesAcc) end(ev *responsesEvent) error {
	var resp endedResponse
	if len(ev.Response) > 0 {
		if err := json.Unmarshal(ev.Response, &resp); err != nil {
			return fmt.Errorf("openai: decode response: %w", err)
		}
	}
	if u := resp.Usage; u != nil {
		// input_tokens already includes the cached part.
		a.usage = agent.TokenUsage{
			PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens,
			CacheReadTokens: u.InputDetails.CachedTokens, CacheWriteTokens: u.InputDetails.CacheWriteTokens,
		}
	}
	switch ev.Type {
	case "response.failed":
		return midStreamErr(resp.Error)
	case "response.incomplete":
		a.incomplete = resp.IncompleteDetails.Reason
		if a.incomplete == "" {
			a.incomplete = "incomplete"
		}
	}
	a.ended = true
	return nil
}

// finish returns the accumulated result, with an error when the response is
// not a complete answer. The partial rides on the result either way.
func (a *responsesAcc) finish(p *Provider) (agent.LLMResult, error) {
	res := agent.LLMResult{Content: a.content.String(), ToolCalls: a.calls, Usage: a.usage}
	switch {
	case a.refused:
		return res, &agent.IncompleteResponseError{Provider: "openai", Reason: "refusal", Kind: agent.IncompleteBlocked}
	case a.incomplete == "":
		if !a.lost {
			res.ProviderMeta = p.encodeItems(a.items, res.Content)
		}
		return res, nil
	}
	kind := agent.IncompleteOther
	switch a.incomplete {
	case "content_filter":
		kind = agent.IncompleteBlocked
	case "max_output_tokens":
		kind = agent.IncompleteTruncated
		ev := agent.LimitExhaustedEvent{Kind: agent.LimitKindProviderMaxTokens, Limit: p.maxTokens, Used: a.usage.CompletionTokens}
		// Arguments that do not parse are what the cap left of them.
		if n := len(res.ToolCalls); n > 0 && !json.Valid([]byte(res.ToolCalls[n-1].ArgsJSON)) {
			res.ToolCalls, a.openCall = res.ToolCalls[:n-1], true
		}
		if a.openCall {
			ev.Reason = agent.LimitReasonIncompleteToolUse
		}
		a.out <- agent.Event(ev)
	}
	return res, &agent.IncompleteResponseError{Provider: "openai", Reason: a.incomplete, Kind: kind}
}

// decodeItem reads an output item. One of a type not read here may have any
// shape, so only its type is looked at.
func decodeItem(raw json.RawMessage) (outputItem, error) {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &kind); err != nil {
		return outputItem{}, fmt.Errorf("openai: decode output item: %w", err)
	}
	switch kind.Type {
	case "reasoning", "message", "function_call":
	default:
		return outputItem{Type: kind.Type}, nil
	}
	var item outputItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return outputItem{}, fmt.Errorf("openai: decode output item: %w", err)
	}
	return item, nil
}

// midStreamErr classifies an error object sent after the 200.
func midStreamErr(raw json.RawMessage) error {
	err := chunkErr(raw)
	if err == nil {
		err = errors.New("the response failed without a reason")
	}
	return fmt.Errorf("openai: mid-stream error: %w", classifyErr(err))
}
