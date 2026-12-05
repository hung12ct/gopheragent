package anthropic

import "testing"

func TestWithMaxTokens_OverridesDefault(t *testing.T) {
	p, err := New("test-key", "claude-sonnet-4-6", WithMaxTokens(4000))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.MaxTokens != 4000 {
		t.Fatalf("WithMaxTokens did not apply: got %d, want 4000", p.MaxTokens)
	}
}

// A flat default above a model's output limit fails every request on that
// model, and a low one truncates thinking models mid-answer.
func TestDefaultMaxTokens_PerModelFamily(t *testing.T) {
	tests := []struct {
		model string
		want  int64
	}{
		{"claude-3-haiku-20240307", 4096},
		{"claude-3-5-haiku-latest", 8192},
		{"claude-3-7-sonnet-latest", 64000},
		{"claude-opus-4-1", 32000},
		{"claude-opus-4-20250514", 32000},
		{"claude-opus-4-5", 64000},
		{"claude-sonnet-4-6", 64000},
		{"claude-haiku-4-5", 64000},
		{"claude-some-future-model", 32000},
	}
	for _, tt := range tests {
		if got := DefaultMaxTokens(tt.model); got != tt.want {
			t.Errorf("DefaultMaxTokens(%q) = %d, want %d", tt.model, got, tt.want)
		}
	}
	p, err := New("test-key", "claude-opus-4-1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.MaxTokens != 32000 {
		t.Fatalf("New must apply the model's default, got %d", p.MaxTokens)
	}
}
