package history

import (
	"context"
	"testing"
)

// An assistant turn's ProviderMeta must survive a save and reload in every
// backend, or the provider cannot replay the turn. MySQL stores messages as
// the same JSON the File backend writes, so the File reload covers its
// encoding.
func TestProviderMeta_RoundTripsThroughBackends(t *testing.T) {
	ctx := context.Background()
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "f", Arguments: "{}"}}, ProviderMeta: []byte(`{"k":"v"}`)},
	}

	inmem := NewInMemSessionManager("sys")
	dir := t.TempDir()
	file, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	for _, sm := range []interface {
		SaveHistory(context.Context, string, []Message) error
	}{inmem, file} {
		if err := sm.SaveHistory(ctx, "s", msgs); err != nil {
			t.Fatalf("SaveHistory: %v", err)
		}
	}
	reloaded, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	for name, sm := range map[string]interface {
		History(context.Context, string) ([]Message, error)
	}{"inmem": inmem, "file": reloaded} {
		got, err := sm.History(ctx, "s")
		if err != nil {
			t.Fatalf("%s History: %v", name, err)
		}
		if len(got) != 3 || string(got[2].ProviderMeta) != `{"k":"v"}` {
			t.Fatalf("%s: ProviderMeta lost: %+v", name, got)
		}
	}
}
