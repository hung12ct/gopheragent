package history

import "context"

// MessageStore is an optional persistence layer for session messages,
// decoupled from session metadata. The default MySQLSessionManager keeps
// messages inside the JSON column on the same row as behavior/async tasks
// (whole-blob storage, simple but writes the entire history on every
// turn). Pass WithMySQLMessageStore to flip to a per-row store —
// MySQLAppendOnlyMessageStore is the canonical implementation; integrators
// can plug in their own (DynamoDB, Redis Streams, S3, etc.).
//
// Sessions saved before the store was plugged in are read from the column and
// move to the store on their next save. Unplugging a store does not move them
// back, and what it holds wins again if it is plugged in later.
type MessageStore interface {
	// Save makes the stored log of sessionKey equal to messages: changed
	// messages are rewritten wherever they sit, and stored ones past the
	// end are removed. Another process may have written since this one last
	// did, so an implementation that writes only the difference must compare
	// with what is stored, not with what it remembers.
	Save(ctx context.Context, sessionKey string, messages []Message) error
	// Load returns every message persisted for sessionKey, in order.
	Load(ctx context.Context, sessionKey string) ([]Message, error)
	// Delete removes every message stored for sessionKey. No-op if none exist.
	Delete(ctx context.Context, sessionKey string) error
	// Count returns how many messages each session holds. Sessions with
	// none may be left out.
	Count(ctx context.Context, sessionKeys []string) (map[string]int, error)
}
