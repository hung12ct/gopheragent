package history

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// fakeMessageStore is an in-memory MessageStore, standing in for one that
// cannot join the manager's transactions.
type fakeMessageStore struct {
	mu   sync.Mutex
	rows map[string][]Message
}

func newFakeMessageStore() *fakeMessageStore {
	return &fakeMessageStore{rows: make(map[string][]Message)}
}

func (f *fakeMessageStore) Save(_ context.Context, key string, msgs []Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[key] = slices.Clone(msgs)
	return nil
}

func (f *fakeMessageStore) Load(_ context.Context, key string) ([]Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rows[key]), nil
}

func (f *fakeMessageStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, key)
	return nil
}

func (f *fakeMessageStore) Count(_ context.Context, keys []string) (map[string]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(keys))
	for _, k := range keys {
		out[k] = len(f.rows[k])
	}
	return out, nil
}

func TestWithMySQLMessageStore_AppliesOption(t *testing.T) {
	store := newFakeMessageStore()
	var cfg mysqlOptions
	WithMySQLMessageStore(store)(&cfg)
	if cfg.messageStore == nil {
		t.Fatal("messageStore not set on options")
	}
}
