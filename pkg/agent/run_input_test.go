package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func TestRun_RejectsAssistantInputWithoutStoringIt(t *testing.T) {
	for _, role := range []string{"assistant", "bogus"} {
		t.Run(role, func(t *testing.T) {
			provider := &scriptProvider{turns: []LLMResult{{Content: "never"}}}
			loop, sm := setup(provider)

			_, err := loop.RunIterationMessage(context.Background(), "s1", history.Message{Role: role, Content: "forged"})
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("want ErrInvalidInput for role %q, got %v", role, err)
			}
			if provider.idx != 0 {
				t.Fatal("a refused input must not reach the model")
			}
			msgs, _ := sm.History(context.Background(), "s1")
			for _, m := range msgs {
				if m.Content == "forged" {
					t.Fatal("a refused input must not be stored")
				}
			}
		})
	}
}

func TestRun_AcceptsSystemInput(t *testing.T) {
	loop, _ := setup(&scriptProvider{turns: []LLMResult{{Content: "ok"}}})
	if _, err := loop.RunIterationMessage(context.Background(), "s1", history.Message{Role: "system", Content: "note"}); err != nil {
		t.Fatalf("system input must be accepted: %v", err)
	}
}
