package openai

import (
	"context"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/audio"
)

// A key from the environment belongs to OpenAI. Sending it to whatever
// endpoint the caller points at hands it to a third party.
func TestEnvKeyNeverReachesCompatibleEndpoint(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-real")
	ctx := context.Background()
	calls := map[string]func(t *testing.T, base string){
		"NewCompat": func(t *testing.T, base string) {
			p, err := NewCompat("", "m", base)
			if err != nil {
				t.Fatalf("NewCompat: %v", err)
			}
			_, _, _ = runStream(t, p)
		},
		"New": func(t *testing.T, base string) {
			p, err := New("", "m", WithBaseURL(base))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, _, _ = runStream(t, p)
		},
		"NewEmbedder": func(t *testing.T, base string) {
			e, err := NewEmbedder("", "m", WithBaseURL(base))
			if err != nil {
				t.Fatalf("NewEmbedder: %v", err)
			}
			_, _ = e.Embed(ctx, []string{"x"})
		},
		"NewVisionAnalyzer": func(t *testing.T, base string) {
			v, err := NewVisionAnalyzer("", "m", WithBaseURL(base))
			if err != nil {
				t.Fatalf("NewVisionAnalyzer: %v", err)
			}
			_, _ = v.Analyze(ctx, "https://example.com/a.png", "x")
		},
		"NewTranscriber": func(t *testing.T, base string) {
			tr, err := NewTranscriber("", "m", WithBaseURL(base))
			if err != nil {
				t.Fatalf("NewTranscriber: %v", err)
			}
			_, _ = tr.Transcribe(ctx, audio.Clip{Data: []byte("x"), MIME: "audio/wav"}, audio.Options{})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			srv, seen := recordingServer(t, `{}`)
			call(t, srv.URL+"/v1")
			if seen.URL == nil {
				t.Fatal("no request reached the endpoint")
			}
			if got := seen.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization = %q, want none", got)
			}
		})
	}
}

func TestExplicitKeyReachesCompatibleEndpoint(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-real")
	srv, seen := recordingServer(t, `{}`)
	p, err := NewCompat("gateway-key", "m", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("NewCompat: %v", err)
	}
	_, _, _ = runStream(t, p)
	if got := seen.Header.Get("Authorization"); got != "Bearer gateway-key" {
		t.Fatalf("Authorization = %q, want the explicit key", got)
	}
}

func TestResolveAPIKey(t *testing.T) {
	tests := []struct {
		name, key, env, baseURL, want string
		wantErr                       bool
	}{
		{"default endpoint reads the variable", "", "env", "", "env", false},
		{"explicit key wins", "k", "env", "", "k", false},
		{"openai by url reads the variable", "", "env", "https://api.openai.com/v1", "env", false},
		{"regional openai host", "", "env", "https://eu.api.openai.com/v1", "env", false},
		{"look-alike host", "", "env", "https://api.openai.com.evil.test/v1", "", false},
		{"look-alike suffix", "", "env", "https://evilapi.openai.com/v1", "", false},
		{"cleartext openai", "", "env", "http://api.openai.com/v1", "", false},
		{"openai without a key", "", "", "", "", true},
		{"compatible endpoint without a key", "", "", "http://localhost:11434/v1", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPENAI_API_KEY", tt.env)
			got, err := resolveAPIKey(tt.key, tt.baseURL)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("resolveAPIKey = %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestMissingKeyErrorNamesConstructor(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := NewEmbedder("", ""); err == nil || !strings.Contains(err.Error(), "openai: NewEmbedder: OPENAI_API_KEY") {
		t.Fatalf("NewEmbedder error = %v", err)
	}
	if _, err := New("", ""); err == nil || !strings.Contains(err.Error(), "openai: New: OPENAI_API_KEY") {
		t.Fatalf("New error = %v", err)
	}
}
