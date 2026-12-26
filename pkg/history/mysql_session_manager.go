package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultMySQLTableName is the table name used when no WithMySQLTableName
// option is supplied to NewMySQLSessionManagerWithOptions.
const DefaultMySQLTableName = "agent_sessions"

// mysqlIdentRE validates MySQL identifiers passed as table names. Using a
// whitelist prevents SQL injection since table names cannot use ? bindings.
var mysqlIdentRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MySQLOption configures a MySQLSessionManager at construction time.
type MySQLOption func(*mysqlOptions)

type mysqlOptions struct {
	tableName     string
	promptVersion string
	messageStore  MessageStore
}

// WithMySQLMessageStore plugs an alternate MessageStore into the manager.
// When set, messages are persisted via the store (typically a
// MySQLAppendOnlyMessageStore) instead of the JSON column. The session row
// still carries behavior summary, async tasks, and timestamps.
func WithMySQLMessageStore(store MessageStore) MySQLOption {
	return func(o *mysqlOptions) { o.messageStore = store }
}

// WithMySQLTableName overrides the default "agent_sessions" table name.
// Useful when multiple agents share a single database and need isolated
// tables (e.g. "chatbot_sessions", "boa_sessions"). The name must match
// the standard SQL identifier format: [A-Za-z_][A-Za-z0-9_]*.
func WithMySQLTableName(name string) MySQLOption {
	return func(o *mysqlOptions) { o.tableName = name }
}

// MySQLSessionManager implements SessionManager using MySQL for persistence.
// History survives server restarts. Optionally supports background behavior summarization.
//
// Every read goes to the database and nothing is cached, so several
// processes can serve the same sessions. Runs of one session must still not
// overlap: a save replaces the whole history, and the later one wins.
type MySQLSessionManager struct {
	db              mysqlAutocommit
	tableName       string
	mu              sync.Mutex  // guards summaries
	summaries       summaryRuns // in flight in this process
	SystemPrompt    string
	SummaryProvider SummaryProvider // if nil, background summarization is disabled
	// PromptVersion: see InMemSessionManager.PromptVersion. Same semantics.
	PromptVersion string
	// MessageStore, when non-nil, replaces the JSON-column message
	// persistence path with per-row storage. See WithMySQLMessageStore.
	MessageStore MessageStore
}

// WithMySQLPromptVersion is the option-style constructor variant for setting
// the prompt version tag at construction. Pass to NewMySQLSessionManagerWithOptions.
func WithMySQLPromptVersion(version string) MySQLOption {
	return func(o *mysqlOptions) { o.promptVersion = version }
}

// NewMySQLSessionManager creates a MySQL-backed session manager using the
// default table name "agent_sessions". For multi-tenant deployments where
// multiple agents share one database, use NewMySQLSessionManagerWithOptions
// with WithMySQLTableName.
// An optional systemPrompt can be provided; defaults to a generic assistant prompt.
func NewMySQLSessionManager(db *sql.DB, systemPrompt ...string) (*MySQLSessionManager, error) {
	sp := ""
	if len(systemPrompt) > 0 {
		sp = systemPrompt[0]
	}
	return NewMySQLSessionManagerWithOptions(db, sp)
}

// NewMySQLSessionManagerWithOptions creates a MySQL-backed session manager
// with explicit configuration options. Pass WithMySQLTableName to override
// the default table name.
//
// Tables created by older versions gain missing columns here and otherwise
// stay as they are. New tables compare session keys byte by byte and keep
// updated_at in microseconds; an older table takes the database's collation
// (usually one where "Bob" and "bob" are the same session) and whole
// seconds. To convert one, with no writers running:
//
//	ALTER TABLE agent_sessions
//	    MODIFY session_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
//	    MODIFY updated_at TIMESTAMP(6) NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6);
//	ALTER TABLE agent_messages -- with a MySQLAppendOnlyMessageStore
//	    MODIFY session_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL;
func NewMySQLSessionManagerWithOptions(db *sql.DB, systemPrompt string, opts ...MySQLOption) (*MySQLSessionManager, error) {
	cfg := mysqlOptions{tableName: DefaultMySQLTableName}
	for _, opt := range opts {
		opt(&cfg)
	}
	if !mysqlIdentRE.MatchString(cfg.tableName) {
		return nil, fmt.Errorf("history: invalid MySQL table name %q (must match [A-Za-z_][A-Za-z0-9_]*)", cfg.tableName)
	}

	createStmt := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			session_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PRIMARY KEY,
			messages    JSON NOT NULL,
			behavior    TEXT,
			async_tasks JSON,
			updated_at  TIMESTAMP(6) NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
			deleted_at  TIMESTAMP NULL DEFAULT NULL,
			title       VARCHAR(512) NULL DEFAULT NULL,
			summarized_messages INT NOT NULL DEFAULT 0,
			INDEX idx_deleted_at (deleted_at),
			INDEX idx_updated_at (updated_at)
		)`, cfg.tableName)
	if _, err := db.Exec(createStmt); err != nil {
		return nil, fmt.Errorf("failed to create session table: %w", err)
	}
	// Idempotent migrations for tables created by older versions.
	for _, column := range []string{
		"deleted_at TIMESTAMP NULL DEFAULT NULL",
		"title VARCHAR(512) NULL DEFAULT NULL",
		"summarized_messages INT NOT NULL DEFAULT 0",
	} {
		if err := addMySQLColumn(db, cfg.tableName, column); err != nil {
			return nil, err
		}
	}
	for _, idx := range []struct{ name, cols string }{
		{"idx_deleted_at", "(deleted_at)"},
		// idx_updated_at backs the sidebar query
		// `WHERE session_key LIKE ? ORDER BY updated_at DESC LIMIT N`
		// which would otherwise filesort over every prefix-matching row.
		{"idx_updated_at", "(updated_at)"},
	} {
		idxStmt := fmt.Sprintf("ALTER TABLE %s ADD INDEX %s %s", cfg.tableName, idx.name, idx.cols)
		if _, err := db.Exec(idxStmt); err != nil && !isMySQLDuplicateKey(err) {
			log.Printf("[MySQLSessionManager] add %s: %v", idx.name, err)
		}
	}

	sp := "You are an AI assistant."
	if systemPrompt != "" {
		sp = systemPrompt
	}
	return &MySQLSessionManager{
		db:            mysqlAutocommit{db},
		tableName:     cfg.tableName,
		summaries:     make(summaryRuns),
		SystemPrompt:  sp,
		PromptVersion: cfg.promptVersion,
		MessageStore:  cfg.messageStore,
	}, nil
}

// storedSession is what a session's row (and message store) holds.
type storedSession struct {
	messages   []Message
	behavior   string
	summarized int
}

// load reads a session, or nil when it has no row.
func (sm *MySQLSessionManager) load(ctx context.Context, sessionKey string) (*storedSession, error) {
	var column []byte
	var behavior sql.NullString
	var out storedSession
	err := sm.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT messages, behavior, summarized_messages FROM %s WHERE session_key = ?", sm.tableName), sessionKey,
	).Scan(&column, &behavior, &out.summarized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("history: read session %q: %w", sessionKey, err)
	}
	out.behavior = behavior.String
	if err := json.Unmarshal(column, &out.messages); err != nil {
		return nil, fmt.Errorf("history: decode session %q: %w", sessionKey, err)
	}
	// A save through the message store empties the column, so messages in it
	// are newer than any the store holds: the session was last saved before
	// the store was plugged in. The next save moves them.
	if sm.MessageStore != nil && len(out.messages) == 0 {
		if out.messages, err = sm.MessageStore.Load(ctx, sessionKey); err != nil {
			return nil, fmt.Errorf("history: load messages of session %q: %w", sessionKey, err)
		}
	}
	return &out, nil
}

// History returns the persisted message log for sessionKey, read from MySQL
// (and the MessageStore when configured). A read or decoding failure is an
// error, not an empty session: the next save would write the new turn over
// the stored conversation.
func (sm *MySQLSessionManager) History(ctx context.Context, sessionKey string) ([]Message, error) {
	stored, err := sm.load(ctx, sessionKey)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		stored = &storedSession{}
	}
	return withSystemPrompt(stored.messages, composeSystemPrompt(sm.SystemPrompt, sm.PromptVersion, stored.behavior)), nil
}

// SaveHistory replaces the session's messages, in one transaction when they
// live in a MySQLAppendOnlyMessageStore on the same database. Triggers
// background summarization when the configured threshold is crossed.
func (sm *MySQLSessionManager) SaveHistory(ctx context.Context, sessionKey string, msgs []Message) error {
	if err := sm.writeMessages(ctx, sessionKey, msgs, "", 0); err != nil {
		return fmt.Errorf("history: save session %q: %w", sessionKey, err)
	}
	if sm.SummaryProvider != nil {
		sm.maybeSummarize(ctx, sessionKey, msgs)
	}
	return nil
}

// writeMessages upserts the session's messages. behavior and summarized are
// for a new row only; an existing one keeps its own.
func (sm *MySQLSessionManager) writeMessages(ctx context.Context, sessionKey string, msgs []Message, behavior string, summarized int) error {
	column := "[]"
	if sm.MessageStore == nil && len(msgs) > 0 {
		data, err := json.Marshal(msgs)
		if err != nil {
			return err
		}
		column = string(data)
	}
	upsert := func(q mysqlQueryer) error {
		_, err := q.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (session_key, messages, behavior, summarized_messages) VALUES (?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE messages = VALUES(messages), updated_at = CURRENT_TIMESTAMP(6)`, sm.tableName),
			sessionKey, column, behavior, summarized)
		return err
	}
	if sm.MessageStore == nil {
		return upsert(sm.db)
	}
	store := sm.txStore()
	if store == nil {
		// Messages first: until the row is written, a session moving out of
		// the column still reads from it.
		if err := sm.MessageStore.Save(ctx, sessionKey, msgs); err != nil {
			return err
		}
		return upsert(sm.db)
	}
	// The row first: its lock puts writers of one session in line.
	return inMySQLTx(ctx, sm.db.DB, func(tx *sql.Tx) error {
		if err := upsert(tx); err != nil {
			return err
		}
		return store.saveTx(ctx, tx, sessionKey, msgs)
	})
}

// txStore returns the message store when its rows can be written in the
// manager's own transactions, or nil.
func (sm *MySQLSessionManager) txStore() *MySQLAppendOnlyMessageStore {
	if store, ok := sm.MessageStore.(*MySQLAppendOnlyMessageStore); ok && store.db == sm.db.DB {
		return store
	}
	return nil
}

// maybeSummarize starts a background summary of a session just saved, when
// due. The history is safe by now, so a failure here is only logged.
func (sm *MySQLSessionManager) maybeSummarize(ctx context.Context, sessionKey string, msgs []Message) {
	if len(msgs) == 0 {
		return
	}
	var behavior sql.NullString
	var stored int
	err := sm.db.QueryRowContext(ctx, fmt.Sprintf("SELECT behavior, summarized_messages FROM %s WHERE session_key = ?", sm.tableName), sessionKey).Scan(&behavior, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return // deleted meanwhile
	}
	counted := countAfterSave(stored, len(msgs))
	if err == nil && counted != stored {
		_, err = sm.db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET summarized_messages = ?, updated_at = updated_at WHERE session_key = ?", sm.tableName), counted, sessionKey)
	}
	if err != nil {
		log.Printf("[MySQLSessionManager] summary state of %q: %v", sessionKey, err)
		return
	}
	sm.mu.Lock()
	run := sm.summaries.begin(sessionKey, msgs, counted, behavior.String)
	if run != nil {
		run.msgs = slices.Clone(run.msgs) // the caller owns msgs
	}
	sm.mu.Unlock()
	if run != nil {
		go sm.summarize(sessionKey, run)
	}
}

// summarize runs one background summary and stores its profile, unless the
// session was deleted or its profile replaced meanwhile (by another process,
// say). The messages count as read either way: a failing model is asked
// again after the next batch, not on every save.
func (sm *MySQLSessionManager) summarize(sessionKey string, run *summaryRun) {
	updated, err := summarize(sm.SummaryProvider, run.msgs, run.previous)
	sm.mu.Lock()
	current := sm.summaries[sessionKey] == run
	sm.mu.Unlock()
	if current {
		profile := updated
		if err != nil {
			profile = run.previous
		}
		ctx, cancel := context.WithTimeout(context.Background(), mysqlSummaryWriteTimeout)
		_, werr := sm.db.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET behavior = ?, summarized_messages = ?, updated_at = updated_at
			WHERE session_key = ? AND COALESCE(behavior, '') = ?`, sm.tableName), profile, run.upTo, sessionKey, run.previous)
		cancel()
		err = errors.Join(err, werr)
	}
	// Ended only after the write, so the next summary reads this profile.
	sm.mu.Lock()
	sm.summaries.end(sessionKey, run)
	sm.mu.Unlock()
	logSummary(sessionKey, err)
}

// mysqlSummaryWriteTimeout bounds the profile writes, which have no caller's
// context to end them.
const mysqlSummaryWriteTimeout = 30 * time.Second

// AsyncTasks returns the background tasks parked on sessionKey.
func (sm *MySQLSessionManager) AsyncTasks(ctx context.Context, sessionKey string) (map[string]AsyncTask, error) {
	var raw []byte
	err := sm.db.QueryRowContext(ctx, fmt.Sprintf("SELECT async_tasks FROM %s WHERE session_key = ?", sm.tableName), sessionKey).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("history: read async tasks of %q: %w", sessionKey, err)
	}
	var tasks map[string]AsyncTask
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &tasks); err != nil {
			return nil, fmt.Errorf("history: decode async tasks of %q: %w", sessionKey, err)
		}
	}
	if tasks == nil {
		tasks = map[string]AsyncTask{}
	}
	return tasks, nil
}

// SaveAsyncTasks replaces the session's task map, creating the session when
// it has no row yet. History saves never touch it, so they cannot undo a
// concurrent FinishAsyncTask.
func (sm *MySQLSessionManager) SaveAsyncTasks(ctx context.Context, sessionKey string, tasks map[string]AsyncTask) error {
	if tasks == nil {
		tasks = map[string]AsyncTask{}
	}
	data, err := json.Marshal(tasks)
	if err != nil {
		return fmt.Errorf("history: encode async tasks of %q: %w", sessionKey, err)
	}
	if _, err := sm.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (session_key, messages, async_tasks) VALUES (?, '[]', ?)
		ON DUPLICATE KEY UPDATE async_tasks = VALUES(async_tasks), updated_at = updated_at`, sm.tableName), sessionKey, string(data)); err != nil {
		return fmt.Errorf("history: save async tasks of %q: %w", sessionKey, err)
	}
	return nil
}

// FinishAsyncTask stores task only when the session row currently holds a
// task with the same TaskID. The check and the write run in one transaction
// under a row lock, so a concurrent Delete either wins (nothing is written)
// or waits; the row is never re-created.
func (sm *MySQLSessionManager) FinishAsyncTask(ctx context.Context, sessionKey string, task AsyncTask) (bool, error) {
	stored := false
	err := inMySQLTx(ctx, sm.db.DB, func(tx *sql.Tx) (err error) {
		stored, err = sm.finishAsyncTask(ctx, tx, sessionKey, task)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("history: finish async task %q: %w", task.TaskID, err)
	}
	return stored, nil
}

func (sm *MySQLSessionManager) finishAsyncTask(ctx context.Context, tx *sql.Tx, sessionKey string, task AsyncTask) (bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT async_tasks FROM %s WHERE session_key = ? FOR UPDATE", sm.tableName), sessionKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read: %w", err)
	}
	var tasks map[string]AsyncTask
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &tasks); err != nil {
			return false, fmt.Errorf("decode: %w", err)
		}
	}
	if _, ok := tasks[task.TaskID]; !ok {
		return false, nil
	}
	tasks[task.TaskID] = task
	data, err := json.Marshal(tasks)
	if err != nil {
		return false, fmt.Errorf("encode: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET async_tasks = ?, updated_at = updated_at WHERE session_key = ?", sm.tableName), string(data), sessionKey); err != nil {
		return false, fmt.Errorf("write: %w", err)
	}
	return true, nil
}

// UpdateBehaviorSummary replaces the session's behavior profile. No-op for a
// session with no row.
func (sm *MySQLSessionManager) UpdateBehaviorSummary(sessionKey string, newSummary string) error {
	ctx, cancel := context.WithTimeout(context.Background(), mysqlSummaryWriteTimeout)
	defer cancel()
	if _, err := sm.db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET behavior = ?, updated_at = updated_at WHERE session_key = ?", sm.tableName), newSummary, sessionKey); err != nil {
		return fmt.Errorf("history: update behavior summary of %q: %w", sessionKey, err)
	}
	return nil
}

// Fork creates a new session whose message history is a copy of the first
// atIndex messages from sessionKey. The copy is persisted by inserting a new
// row in agent_sessions. See SessionManager.Fork for full semantics.
func (sm *MySQLSessionManager) Fork(ctx context.Context, sessionKey string, atIndex int) (string, error) {
	if atIndex < 0 {
		return "", fmt.Errorf("history: fork atIndex must be >= 0, got %d", atIndex)
	}
	src, err := sm.load(ctx, sessionKey)
	if err != nil {
		return "", fmt.Errorf("history: fork: %w", err)
	}
	if src == nil {
		return "", fmt.Errorf("history: fork source session %q not found", sessionKey)
	}
	newKey, err := newForkKey(sessionKey)
	if err != nil {
		return "", err
	}
	msgs := forkMessages(src.messages, sm.SystemPrompt, sm.PromptVersion, src.behavior, atIndex)
	if err := sm.writeMessages(ctx, newKey, msgs, src.behavior, countAfterSave(src.summarized, len(msgs))); err != nil {
		return "", fmt.Errorf("history: fork persist %q: %w", newKey, err)
	}
	return newKey, nil
}

// Delete removes the session's row and its messages in the MessageStore, if
// one is plugged in. Deleting a non-existent session is a no-op.
func (sm *MySQLSessionManager) Delete(ctx context.Context, sessionKey string) error {
	sm.mu.Lock()
	delete(sm.summaries, sessionKey)
	sm.mu.Unlock()
	if err := sm.deleteSession(ctx, sessionKey); err != nil {
		return fmt.Errorf("history: delete session %q: %w", sessionKey, err)
	}
	return nil
}

func (sm *MySQLSessionManager) deleteSession(ctx context.Context, sessionKey string) error {
	store := sm.txStore()
	if store == nil {
		// Messages first: if the row's delete fails, deleting again works.
		if sm.MessageStore != nil {
			if err := sm.MessageStore.Delete(ctx, sessionKey); err != nil {
				return fmt.Errorf("message store: %w", err)
			}
		}
		return sm.deleteRows(ctx, sm.db, []any{sessionKey})
	}
	// The row first, as in writeMessages.
	return inMySQLTx(ctx, sm.db.DB, func(tx *sql.Tx) error {
		if err := sm.deleteRows(ctx, tx, []any{sessionKey}); err != nil {
			return err
		}
		return store.deleteKeys(ctx, tx, []any{sessionKey})
	})
}

func (sm *MySQLSessionManager) deleteRows(ctx context.Context, q mysqlQueryer, keys []any) error {
	_, err := q.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE session_key IN (%s)", sm.tableName, sqlList("?", len(keys))), keys...)
	return err
}

// Query lists sessions whose key starts with prefix. See SessionManager.Query
// for full semantics. Backed by `WHERE session_key LIKE ?` with the prefix
// LIKE-escaped — `_` and `%` in the prefix are treated literally.
func (sm *MySQLSessionManager) Query(ctx context.Context, prefix string, opts SessionQueryOpts) ([]SessionMeta, error) {
	conds := []string{"session_key LIKE ? ESCAPE '!'"}
	args := []any{escapeLikePrefix(prefix) + "%"}
	if !opts.IncludeDeleted {
		conds = append(conds, "deleted_at IS NULL")
	}
	order := "updated_at DESC, session_key DESC"
	switch opts.OrderBy {
	case SessionMetaOrderOldest:
		order = "updated_at ASC, session_key ASC"
	case SessionMetaOrderKey:
		order = "session_key ASC"
	}
	q := fmt.Sprintf(`
		SELECT session_key, updated_at, deleted_at, title, IF(JSON_TYPE(messages) = 'ARRAY', JSON_LENGTH(messages), 0)
		FROM %s
		WHERE %s
		ORDER BY %s
	`, sm.tableName, strings.Join(conds, " AND "), order)
	if opts.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", opts.Limit)
		if opts.Offset > 0 {
			q += fmt.Sprintf(" OFFSET %d", opts.Offset)
		}
	} else if opts.Offset > 0 {
		// MySQL requires LIMIT before OFFSET; use a large sentinel.
		q += fmt.Sprintf(" LIMIT 18446744073709551615 OFFSET %d", opts.Offset)
	}

	rows, err := sm.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("history: query: %w", err)
	}
	defer rows.Close()

	out := make([]SessionMeta, 0, 16)
	for rows.Next() {
		var key string
		var updatedAt sql.NullTime
		var deletedAt sql.NullTime
		var title sql.NullString
		var msgCount sql.NullInt64
		if err := rows.Scan(&key, &updatedAt, &deletedAt, &title, &msgCount); err != nil {
			return nil, fmt.Errorf("history: query scan: %w", err)
		}
		meta := SessionMeta{Key: key, UpdatedAt: updatedAt.Time, MessageCount: int(msgCount.Int64), Title: title.String}
		if deletedAt.Valid {
			d := deletedAt.Time
			meta.DeletedAt = &d
		}
		out = append(out, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("history: query iter: %w", err)
	}
	if sm.MessageStore != nil {
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("history: query close: %w", err)
		}
		if err := sm.countStored(ctx, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// countStored fills in the counts of sessions whose messages are in the
// MessageStore, as an empty column shows.
func (sm *MySQLSessionManager) countStored(ctx context.Context, metas []SessionMeta) error {
	keys := make([]string, 0, len(metas))
	for i := range metas {
		if metas[i].MessageCount == 0 {
			keys = append(keys, metas[i].Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	counts, err := sm.MessageStore.Count(ctx, keys)
	if err != nil {
		return fmt.Errorf("history: query: %w", err)
	}
	for i := range metas {
		if metas[i].MessageCount == 0 {
			metas[i].MessageCount = counts[metas[i].Key]
		}
	}
	return nil
}

// SoftDelete sets deleted_at = NOW() on the row. Query leaves the session
// out by default; History still returns it until it is purged.
func (sm *MySQLSessionManager) SoftDelete(ctx context.Context, sessionKey string) error {
	q := fmt.Sprintf("UPDATE %s SET deleted_at = NOW(), updated_at = updated_at WHERE session_key = ? AND deleted_at IS NULL", sm.tableName)
	if _, err := sm.db.ExecContext(ctx, q, sessionKey); err != nil {
		return fmt.Errorf("history: soft delete %q: %w", sessionKey, err)
	}
	return nil
}

// Restore clears deleted_at on the row.
func (sm *MySQLSessionManager) Restore(ctx context.Context, sessionKey string) error {
	q := fmt.Sprintf("UPDATE %s SET deleted_at = NULL, updated_at = updated_at WHERE session_key = ?", sm.tableName)
	if _, err := sm.db.ExecContext(ctx, q, sessionKey); err != nil {
		return fmt.Errorf("history: restore %q: %w", sessionKey, err)
	}
	return nil
}

// SetTitle implements agent.SessionTitler. Updates the session row's
// title column. Empty title is stored as NULL so Query returns it as
// "". Calling SetTitle for a session that does not yet have a row is a
// no-op — the title is meaningful only alongside persisted history,
// and the typical caller (post-EventTypeSessionCreated handler) runs
// after the first SaveHistory.
func (sm *MySQLSessionManager) SetTitle(ctx context.Context, sessionKey string, title string) error {
	var arg any
	if title == "" {
		arg = nil
	} else {
		arg = title
	}
	q := fmt.Sprintf("UPDATE %s SET title = ?, updated_at = updated_at WHERE session_key = ?", sm.tableName)
	if _, err := sm.db.ExecContext(ctx, q, arg, sessionKey); err != nil {
		return fmt.Errorf("history: set title %q: %w", sessionKey, err)
	}
	return nil
}

// PurgeDeletedBefore hard-deletes every soft-deleted session whose
// deleted_at is strictly older than `before`, with its messages. Returns the
// count purged; on an error, the sessions before it are already gone.
func (sm *MySQLSessionManager) PurgeDeletedBefore(ctx context.Context, before time.Time) (int, error) {
	var n int
	var err error
	if store := sm.txStore(); store != nil {
		n, err = sm.purgeWithRows(ctx, store, before)
	} else if sm.MessageStore != nil {
		n, err = sm.purgeWithStore(ctx, before)
	} else {
		n, err = sm.purgeRow(ctx, "", before)
	}
	if err != nil {
		return n, fmt.Errorf("history: purge: %w", err)
	}
	return n, nil
}

// purgeRow deletes the purgeable rows, or only sessionKey's when it is set
// and still purgeable.
func (sm *MySQLSessionManager) purgeRow(ctx context.Context, sessionKey string, before time.Time) (int, error) {
	q, args := fmt.Sprintf("DELETE FROM %s WHERE deleted_at < ?", sm.tableName), []any{before}
	if sessionKey != "" {
		q, args = q+" AND session_key = ?", append(args, sessionKey)
	}
	res, err := sm.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// purgeWithRows deletes sessions and their message rows, a batch to a
// transaction. The keys are read under a lock: a session restored meanwhile
// is either seen as restored or waits, and keeps its messages.
func (sm *MySQLSessionManager) purgeWithRows(ctx context.Context, store *MySQLAppendOnlyMessageStore, before time.Time) (int, error) {
	purged := 0
	for {
		var keys []any
		err := inMySQLTx(ctx, sm.db.DB, func(tx *sql.Tx) error {
			var err error
			if keys, err = sm.purgeable(ctx, tx, before, "FOR UPDATE"); err != nil || len(keys) == 0 {
				return err
			}
			if err := sm.deleteRows(ctx, tx, keys); err != nil {
				return err
			}
			return store.deleteKeys(ctx, tx, keys)
		})
		if err != nil {
			return purged, err
		}
		purged += len(keys)
		if len(keys) < sessionBatch {
			return purged, nil
		}
	}
}

// purgeWithStore is for a store that cannot join a transaction. The row goes
// first, and only if still purgeable, so a session restored meanwhile keeps
// its messages.
func (sm *MySQLSessionManager) purgeWithStore(ctx context.Context, before time.Time) (int, error) {
	purged := 0
	for {
		keys, err := sm.purgeable(ctx, sm.db, before, "")
		if err != nil || len(keys) == 0 {
			return purged, err
		}
		for _, k := range keys {
			key := k.(string)
			n, err := sm.purgeRow(ctx, key, before)
			if err != nil {
				return purged, err
			}
			if n == 0 {
				continue
			}
			purged++
			if err := sm.MessageStore.Delete(ctx, key); err != nil {
				return purged, fmt.Errorf("message store: session %q: %w", key, err)
			}
		}
	}
}

// purgeable returns up to sessionBatch keys to purge.
func (sm *MySQLSessionManager) purgeable(ctx context.Context, q mysqlQueryer, before time.Time, lock string) ([]any, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("SELECT session_key FROM %s WHERE deleted_at < ? LIMIT %d %s", sm.tableName, sessionBatch, lock), before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []any
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}
