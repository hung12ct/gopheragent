package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// DefaultMySQLMessagesTableName is the table used by
// MySQLAppendOnlyMessageStore when no override is provided.
const DefaultMySQLMessagesTableName = "agent_messages"

const (
	// A write statement carries at most this many messages, and starts a
	// new one past this many bytes, to stay under max_allowed_packet.
	messageBatchRows  = 500
	messageBatchBytes = 1 << 20
	// sessionBatch bounds the keys of one IN list.
	sessionBatch = 500
)

// MySQLAppendOnlyMessageStore stores each message as its own row keyed by
// (session_key, idx). A save writes only the rows that differ from what is
// stored, sidestepping the JSON-column row-size cap that bites long sessions
// when messages live inside a single blob.
//
// Schema:
//
//	CREATE TABLE agent_messages (
//	    session_key    VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
//	    idx            INT UNSIGNED NOT NULL,
//	    payload        JSON NOT NULL,
//	    payload_digest BINARY(32) NULL,
//	    created_at     TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
//	    PRIMARY KEY (session_key, idx),
//	    INDEX idx_session_created (session_key, created_at)
//	)
//
// A table created by an older version gains payload_digest on construction
// and keeps its key collation; see NewMySQLSessionManagerWithOptions for the
// optional ALTER. Do not let that version write to the table alongside this
// one: it leaves payload_digest stale, and a later save may then skip a row.
//
// Used by a MySQLSessionManager on the same *sql.DB, its writes join the
// manager's transactions.
type MySQLAppendOnlyMessageStore struct {
	db        *sql.DB
	tableName string
}

// NewMySQLAppendOnlyMessageStore constructs the store and creates or
// upgrades its table. tableName is validated against SQL identifier rules;
// pass "" to use DefaultMySQLMessagesTableName.
func NewMySQLAppendOnlyMessageStore(db *sql.DB, tableName string) (*MySQLAppendOnlyMessageStore, error) {
	if tableName == "" {
		tableName = DefaultMySQLMessagesTableName
	}
	if !mysqlIdentRE.MatchString(tableName) {
		return nil, fmt.Errorf("history: invalid messages table name %q", tableName)
	}
	createStmt := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			session_key    VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			idx            INT UNSIGNED NOT NULL,
			payload        JSON NOT NULL,
			payload_digest BINARY(32) NULL,
			created_at     TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (session_key, idx),
			INDEX idx_session_created (session_key, created_at)
		)`, tableName)
	if _, err := db.Exec(createStmt); err != nil {
		return nil, fmt.Errorf("history: create messages table: %w", err)
	}
	if err := addMySQLColumn(db, tableName, "payload_digest BINARY(32) NULL"); err != nil {
		return nil, err
	}
	return &MySQLAppendOnlyMessageStore{db: db, tableName: tableName}, nil
}

// Save implements MessageStore in one transaction.
func (s *MySQLAppendOnlyMessageStore) Save(ctx context.Context, sessionKey string, messages []Message) error {
	return inMySQLTx(ctx, s.db, func(tx *sql.Tx) error { return s.saveTx(ctx, tx, sessionKey, messages) })
}

// messageRow is one encoded message at its index.
type messageRow struct {
	idx     int
	payload []byte
	digest  [sha256.Size]byte
}

// saveTx writes the rows whose digest differs from the stored one and
// removes the rows past the end.
func (s *MySQLAppendOnlyMessageStore) saveTx(ctx context.Context, tx *sql.Tx, sessionKey string, messages []Message) error {
	stored, extra, err := s.digests(ctx, tx, sessionKey, len(messages))
	if err != nil {
		return err
	}
	if extra {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE session_key = ? AND idx >= ?", s.tableName), sessionKey, len(messages)); err != nil {
			return fmt.Errorf("history: truncate tail: %w", err)
		}
	}
	batch := make([]messageRow, 0, min(len(messages), messageBatchRows))
	size := 0
	for i := range messages {
		payload, err := json.Marshal(messages[i])
		if err != nil {
			return fmt.Errorf("history: marshal msg %d: %w", i, err)
		}
		row := messageRow{idx: i, payload: payload, digest: sha256.Sum256(payload)}
		if bytes.Equal(stored[i], row.digest[:]) {
			continue
		}
		if len(batch) == messageBatchRows || (len(batch) > 0 && size+len(payload) > messageBatchBytes) {
			if err := s.writeRows(ctx, tx, sessionKey, batch); err != nil {
				return err
			}
			batch, size = batch[:0], 0
		}
		batch = append(batch, row)
		size += len(payload)
	}
	return s.writeRows(ctx, tx, sessionKey, batch)
}

// digests returns the stored digest of rows 0..n-1 (nil for a missing row,
// or one an older version wrote) and whether rows exist past them.
func (s *MySQLAppendOnlyMessageStore) digests(ctx context.Context, tx *sql.Tx, sessionKey string, n int) (out [][]byte, extra bool, err error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT idx, payload_digest FROM %s WHERE session_key = ?", s.tableName), sessionKey)
	if err != nil {
		return nil, false, fmt.Errorf("history: read message digests: %w", err)
	}
	defer rows.Close()
	out = make([][]byte, n)
	for rows.Next() {
		var idx int
		var digest []byte
		if err := rows.Scan(&idx, &digest); err != nil {
			return nil, false, fmt.Errorf("history: scan message digest: %w", err)
		}
		if idx < n {
			out[idx] = digest
		} else {
			extra = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("history: iterate message digests: %w", err)
	}
	return out, extra, nil
}

func (s *MySQLAppendOnlyMessageStore) writeRows(ctx context.Context, tx *sql.Tx, sessionKey string, batch []messageRow) error {
	if len(batch) == 0 {
		return nil
	}
	args := make([]any, 0, len(batch)*4)
	for i := range batch {
		args = append(args, sessionKey, batch[i].idx, string(batch[i].payload), batch[i].digest[:])
	}
	q := fmt.Sprintf(`INSERT INTO %s (session_key, idx, payload, payload_digest) VALUES %s
		ON DUPLICATE KEY UPDATE payload = VALUES(payload), payload_digest = VALUES(payload_digest)`,
		s.tableName, sqlList("(?, ?, ?, ?)", len(batch)))
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("history: write messages: %w", err)
	}
	return nil
}

// Load returns every message for sessionKey, ordered by idx.
func (s *MySQLAppendOnlyMessageStore) Load(ctx context.Context, sessionKey string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("SELECT payload FROM %s WHERE session_key = ? ORDER BY idx ASC", s.tableName), sessionKey)
	if err != nil {
		return nil, fmt.Errorf("history: load messages: %w", err)
	}
	defer rows.Close()
	out := make([]Message, 0, 16)
	var raw []byte
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("history: scan message row: %w", err)
		}
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("history: unmarshal message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("history: iterate messages: %w", err)
	}
	return out, nil
}

// Delete removes every row for sessionKey.
func (s *MySQLAppendOnlyMessageStore) Delete(ctx context.Context, sessionKey string) error {
	return s.deleteKeys(ctx, mysqlAutocommit{s.db}, []any{sessionKey})
}

func (s *MySQLAppendOnlyMessageStore) deleteKeys(ctx context.Context, q mysqlQueryer, keys []any) error {
	if len(keys) == 0 {
		return nil
	}
	if _, err := q.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE session_key IN (%s)", s.tableName, sqlList("?", len(keys))), keys...); err != nil {
		return fmt.Errorf("history: delete messages: %w", err)
	}
	return nil
}

// Count implements MessageStore.
func (s *MySQLAppendOnlyMessageStore) Count(ctx context.Context, sessionKeys []string) (map[string]int, error) {
	out := make(map[string]int, len(sessionKeys))
	args := make([]any, 0, min(len(sessionKeys), sessionBatch))
	for chunk := range slices.Chunk(sessionKeys, sessionBatch) {
		args = args[:0]
		for _, k := range chunk {
			args = append(args, k)
		}
		if err := s.countChunk(ctx, args, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *MySQLAppendOnlyMessageStore) countChunk(ctx context.Context, keys []any, out map[string]int) error {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("SELECT session_key, COUNT(*) FROM %s WHERE session_key IN (%s) GROUP BY session_key", s.tableName, sqlList("?", len(keys))), keys...)
	if err != nil {
		return fmt.Errorf("history: count messages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return fmt.Errorf("history: scan message count: %w", err)
		}
		out[key] = n
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("history: iterate message counts: %w", err)
	}
	return nil
}

// sqlList repeats item n times, comma-separated.
func sqlList(item string, n int) string {
	return strings.TrimSuffix(strings.Repeat(item+",", n), ",")
}
