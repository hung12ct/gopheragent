package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// mysqlQueryer is what *sql.DB and *sql.Tx share.
type mysqlQueryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// mysqlAttempts bounds how often a write MySQL rolled back to break a
// deadlock is run. A single statement can be the victim too: it locks a row
// and its index entries one by one.
const mysqlAttempts = 5

// retryMySQLDeadlock runs f again while it fails as a deadlock's victim.
func retryMySQLDeadlock(ctx context.Context, f func() error) error {
	for attempt := 1; ; attempt++ {
		err := f()
		if err == nil || attempt == mysqlAttempts || !isMySQLDeadlock(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

// inMySQLTx runs f in a transaction, again when it was a deadlock's victim.
func inMySQLTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx) error) error {
	return retryMySQLDeadlock(ctx, func() error { return runMySQLTx(ctx, db, f) })
}

// mysqlAutocommit runs single statements outside a transaction, again when
// one was a deadlock's victim.
type mysqlAutocommit struct{ *sql.DB }

func (db mysqlAutocommit) ExecContext(ctx context.Context, query string, args ...any) (res sql.Result, err error) {
	err = retryMySQLDeadlock(ctx, func() error {
		res, err = db.DB.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}

func runMySQLTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("history: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("history: commit: %w", err)
	}
	return nil
}

// addMySQLColumn adds a column to a table an older version created.
func addMySQLColumn(db *sql.DB, table, definition string) error {
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", table, definition)); err != nil && !isMySQLDuplicateColumn(err) {
		name, _, _ := strings.Cut(definition, " ")
		return fmt.Errorf("history: add %s column to %s: %w", name, table, err)
	}
	return nil
}

// escapeLikePrefix protects the user-supplied prefix from LIKE-pattern
// metacharacters so callers that pass arbitrary strings (e.g. raw user IDs)
// don't get unexpected wildcard matches. For use with ESCAPE '!': a
// backslash is no escape character under NO_BACKSLASH_ESCAPES.
func escapeLikePrefix(prefix string) string {
	return likeEscaper.Replace(prefix)
}

var likeEscaper = strings.NewReplacer(`!`, `!!`, `%`, `!%`, `_`, `!_`)

// MySQL error-code helpers. We probe by string match because the
// go-sql-driver/mysql error type isn't part of database/sql and importing
// it just for these checks would invert the dep direction.
func isMySQLDuplicateColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Error 1060")
}

func isMySQLDuplicateKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Error 1061")
}

func isMySQLDeadlock(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Error 1213")
}
