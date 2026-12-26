package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/sashabaranov/go-openai"
)

// streamChunk is the part of a chat.completion.chunk this adapter reads. It
// replaces the SDK's type, which drops the error object some gateways put
// beside choices.
type streamChunk struct {
	Choices []struct {
		Delta        streamDelta         `json:"delta"`
		FinishReason openai.FinishReason `json:"finish_reason"`
	} `json:"choices"`
	Usage *openai.Usage   `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type streamDelta struct {
	Content   string            `json:"content"`
	Refusal   string            `json:"refusal"`
	ToolCalls []openai.ToolCall `json:"tool_calls"`
	// Endpoints that show the model's reasoning use one of these names.
	ReasoningContent optionalText `json:"reasoning_content"`
	Reasoning        optionalText `json:"reasoning"`
}

// streamAcc accumulates one streamed response and forwards its events.
type streamAcc struct {
	out     chan<- agent.StreamEvent
	content strings.Builder
	// reasoning is the reasoning_content text only: that is the name an
	// endpoint may require back.
	reasoning strings.Builder
	calls     []*toolCallAccum // in order of arrival
	usage     agent.TokenUsage
	refused   bool
	finish    openai.FinishReason
}

// read consumes stream to its end. A nil return means the response arrived
// whole; how it finished is in a.finish.
func (a *streamAcc) read(stream *openai.ChatCompletionStream) error {
	for {
		raw, err := stream.RecvRaw()
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), a.finish != "" && errors.Is(err, io.ErrUnexpectedEOF):
			// The finish reason completes the answer even when the server
			// never sends [DONE].
			return nil
		case errors.Is(err, io.ErrUnexpectedEOF):
			return fmt.Errorf("openai: stream ended before the response was complete: %w", err)
		default:
			return fmt.Errorf("openai chunk read error: %w", classifyErr(err))
		}
		var chunk streamChunk
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return fmt.Errorf("openai: decode chunk: %w", err)
		}
		if err := chunkErr(chunk.Error); err != nil {
			return fmt.Errorf("openai: mid-stream error: %w", classifyErr(err))
		}
		a.add(&chunk)
	}
}

func (a *streamAcc) add(chunk *streamChunk) {
	// The final chunk carries Usage when StreamOptions.IncludeUsage is set.
	if u := chunk.Usage; u != nil {
		a.usage = agent.TokenUsage{
			PromptTokens:     u.PromptTokens,
			CompletionTokens: u.CompletionTokens,
			TotalTokens:      u.TotalTokens,
		}
		// prompt_tokens already includes the cached part.
		if d := u.PromptTokensDetails; d != nil {
			a.usage.CacheReadTokens = d.CachedTokens
		}
	}
	if len(chunk.Choices) == 0 {
		return
	}
	choice := &chunk.Choices[0]
	if r := choice.FinishReason; r != "" && r != openai.FinishReasonNull {
		a.finish = r
	}
	thought := string(choice.Delta.ReasoningContent)
	a.reasoning.WriteString(thought)
	if thought == "" {
		thought = string(choice.Delta.Reasoning)
	}
	if thought != "" {
		a.out <- agent.Event(agent.ThoughtEvent{Message: thought})
	}
	a.addContent(choice.Delta.Content)
	if text := choice.Delta.Refusal; text != "" {
		a.refused = true
		a.addContent(text)
	}
	for i := range choice.Delta.ToolCalls {
		a.addToolCall(&choice.Delta.ToolCalls[i])
	}
}

func (a *streamAcc) addContent(text string) {
	if text == "" {
		return
	}
	a.content.WriteString(text)
	a.out <- agent.Event(agent.ContentEvent{Text: text})
}

// addToolCall merges one fragment into the latest call at its index, or opens
// a new call. Some compatible servers number every parallel call 0 or send no
// index, so a fragment naming a function under a new ID also opens one. The
// ID alone does not: some servers make up a new one for every fragment.
func (a *streamAcc) addToolCall(tc *openai.ToolCall) {
	idx := 0
	if tc.Index != nil {
		idx = *tc.Index
	}
	var call *toolCallAccum
	for _, c := range slices.Backward(a.calls) {
		if c.index == idx {
			call = c
			break
		}
	}
	if call == nil || (tc.ID != "" && tc.Function.Name != "" && call.id != "" && call.id != tc.ID) {
		call = &toolCallAccum{index: idx}
		a.calls = append(a.calls, call)
	}
	if tc.ID != "" {
		call.id = tc.ID
	}
	if tc.Function.Name != "" {
		call.name = tc.Function.Name
	}
	call.args.WriteString(tc.Function.Arguments)
}

// chunkErr returns the error object of a chunk as the SDK's error type, nil
// when the chunk carries none. Gateways report a failure after the 200 this
// way, with the HTTP status as the code.
func chunkErr(raw json.RawMessage) error {
	switch string(raw) {
	case "", "null", `""`, "{}":
		return nil
	}
	apiErr := new(openai.APIError)
	if json.Unmarshal(raw, apiErr) != nil {
		// Not the documented shape; the text is still the best diagnosis.
		apiErr = &openai.APIError{Message: string(raw)}
	}
	return apiErr
}

// streamDoer makes a stream that stops before its [DONE] line end in
// io.ErrUnexpectedEOF. The SDK reports both endings as io.EOF, which lets a
// response cut by a proxy pass for a finished one.
type streamDoer struct {
	base openai.HTTPDoer
}

func (d streamDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.base.Do(req)
	if err == nil && resp.StatusCode < http.StatusBadRequest && req.Header.Get("Accept") == "text/event-stream" {
		resp.Body = &doneBody{ReadCloser: resp.Body}
	}
	return resp, err
}

// doneBody keeps the last bytes read to tell, at EOF, whether the stream was
// terminated.
type doneBody struct {
	io.ReadCloser
	tail []byte // at most doneTail bytes
}

// doneTail holds "data: [DONE]" with room for line endings around it.
const doneTail = 64

func (b *doneBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n >= doneTail {
		b.tail = append(b.tail[:0], p[n-doneTail:n]...)
	} else if n > 0 {
		b.tail = append(b.tail, p[:n]...)
		if drop := len(b.tail) - doneTail; drop > 0 {
			b.tail = b.tail[:copy(b.tail, b.tail[drop:])]
		}
	}
	if err == io.EOF && !endsWithDone(b.tail) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// endsWithDone reports whether the last non-blank line of tail is the
// terminator. The whole line must match: a chunk's text may quote it.
func endsWithDone(tail []byte) bool {
	line := bytes.TrimSpace(tail)
	if i := bytes.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	return ok && string(bytes.TrimSpace(data)) == "[DONE]"
}
