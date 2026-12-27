package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/sashabaranov/go-openai"
)

// SummaryProvider implements history.SummaryProvider using OpenAI.
// It uses a cheap, fast model (default: gpt-4o-mini) to extract long-term
// behavioral patterns from conversation history, injected back into the
// system prompt on the next turn.
//
// Usage:
//
//	sp, _ := openai.NewSummaryProvider("", "gpt-4o-mini")
//	sm := history.NewInMemSessionManager("You are an assistant.")
//	sm.SummaryProvider = sp
type SummaryProvider struct {
	client   *openai.Client
	model    string
	endpoint string
}

// NewSummaryProvider creates an OpenAI-backed SummaryProvider.
// Auto-discovers OPENAI_API_KEY from environment if apiKey is empty.
// model defaults to "gpt-4o-mini" (cheap + fast — ideal for background summarization).
// Pass WithBaseURL to summarize against an OpenAI-compatible endpoint
// instead of api.openai.com.
func NewSummaryProvider(apiKey, model string, opts ...ClientOption) (*SummaryProvider, error) {
	cfg := clientConfig{detectCut: true}
	for _, opt := range opts {
		opt.applyClient(&cfg)
	}
	client, err := cfg.newClient(apiKey)
	if err != nil {
		return nil, fmt.Errorf("openai: NewSummaryProvider: %w", err)
	}
	if model == "" {
		model = openai.GPT4oMini
	}
	return &SummaryProvider{client: client, model: model, endpoint: strings.TrimSpace(cfg.baseURL)}, nil
}

// SummarizeBehaviors analyzes recent messages and merges new evidence into the
// existing previousSummary, returning an updated behavioral profile paragraph.
// Only newMessages (since last summarization) are analyzed — not the full history.
func (s *SummaryProvider) SummarizeBehaviors(ctx context.Context, newMsgs []history.Message, previousSummary string) (string, error) {
	if len(newMsgs) == 0 {
		return previousSummary, nil
	}

	// Build compact transcript from new messages only (skip system messages)
	var sb strings.Builder
	for _, m := range newMsgs {
		if m.Role == "system" {
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "AI"
		}
		content := m.Content
		if head, cut := firstRunes(content, summaryMessageRunes); cut {
			content = head + "..."
		}
		fmt.Fprintf(&sb, "[%s]: %s\n", strings.ToUpper(role), content)
	}
	if strings.TrimSpace(sb.String()) == "" {
		return previousSummary, nil
	}

	systemPrompt := `You are a behavioral analyst maintaining a running user preference profile.

Given:
1. An existing profile (may be empty on first run)
2. New conversation messages since the last update

Your job: merge new evidence into the existing profile, updating or adding insights.
Output a single updated paragraph (max 150 words) covering:
- Communication style (detailed vs concise, formal vs casual)
- Technical depth (expert, intermediate, beginner)
- Topics of interest or domain focus
- Recurring patterns or pet peeves
- Preferred response format (code, prose, bullets)

Preserve confirmed previous insights. Override only if new evidence contradicts them.
Be specific and actionable — this is injected into the AI system prompt.`

	var userContent strings.Builder
	if previousSummary != "" {
		fmt.Fprintf(&userContent, "EXISTING PROFILE:\n%s\n\n", previousSummary)
	}
	fmt.Fprintf(&userContent, "NEW MESSAGES TO ANALYZE:\n%s", sb.String())

	req := openai.ChatCompletionRequest{
		Model: s.model,
		Messages: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: systemPrompt},
			{Role: openai.ChatMessageRoleUser, Content: userContent.String()},
		},
		Stream: true,
	}
	setMaxTokens(&req, s.endpoint, summaryMaxTokens)

	stream, err := s.client.CreateChatCompletionStream(ctx, req)
	if err != nil {
		return "", fmt.Errorf("summary provider stream error: %w", err)
	}
	defer stream.Close()

	var result strings.Builder
	var finish openai.FinishReason
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) || finish != "" && errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("summary provider chunk error: %w", err)
		}
		if len(resp.Choices) > 0 {
			choice := &resp.Choices[0]
			result.WriteString(choice.Delta.Content)
			if r := choice.FinishReason; r != "" && r != openai.FinishReasonNull {
				finish = r
			}
			if choice.Delta.Refusal != "" {
				return "", errors.New("summary provider: the model refused")
			}
		}
	}
	// A prefix must not replace the profile: what it lacks would be lost.
	if err := finishReasonErr(finish); err != nil {
		return "", fmt.Errorf("summary provider: %w", err)
	}

	// Nothing streamed (a filter, a refusal) is not an empty profile.
	if updated := strings.TrimSpace(result.String()); updated != "" {
		return updated, nil
	}
	return previousSummary, nil
}

// summaryMaxTokens caps the reply. The prompt asks for 150 words, which take
// several times as many tokens in some languages.
const summaryMaxTokens = 1000

// summaryMessageRunes caps each message of the summary transcript.
const summaryMessageRunes = 300

// firstRunes returns the first n runes of s, and whether that cut anything.
func firstRunes(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false // n bytes never hold more than n runes
	}
	for i := range s {
		if n == 0 {
			return s[:i], true
		}
		n--
	}
	return s, false
}
