package history

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// mysqlTestDSNEnv names the DSN of a disposable MySQL database. The tests
// below are skipped when it is unset, e.g.
//
//	docker run -d -e MYSQL_ROOT_PASSWORD=test -e MYSQL_DATABASE=gopheragent -p 3307:3306 mysql:8.4
//	GOPHERAGENT_TEST_MYSQL_DSN='root:test@tcp(127.0.0.1:3307)/gopheragent?parseTime=true' go test ./pkg/history -run MySQLIntegration
const mysqlTestDSNEnv = "GOPHERAGENT_TEST_MYSQL_DSN"

// mysqlTestDB opens the test database and returns a table name unique to
// this test, dropped on cleanup.
func mysqlTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv(mysqlTestDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set", mysqlTestDSNEnv)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	table := fmt.Sprintf("it_sessions_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + table)
		_, _ = db.Exec("DROP TABLE IF EXISTS " + table + "_msgs")
		_ = db.Close()
	})
	return db, table
}

func newTestMySQLManager(t *testing.T, db *sql.DB, table string, opts ...MySQLOption) *MySQLSessionManager {
	t.Helper()
	sm, err := NewMySQLSessionManagerWithOptions(db, "sys", append([]MySQLOption{WithMySQLTableName(table)}, opts...)...)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	return sm
}

func TestMySQLIntegration_FinishAsyncTaskIsUpdateOnly(t *testing.T) {
	db, table := mysqlTestDB(t)
	ctx := context.Background()
	sm := newTestMySQLManager(t, db, table)

	if ok, err := sm.FinishAsyncTask(ctx, "nobody", AsyncTask{TaskID: "t1", Status: "success"}); err != nil || ok {
		t.Fatalf("unknown session: ok=%v err=%v, want false, nil", ok, err)
	}
	if err := sm.SaveAsyncTasks(ctx, "s1", map[string]AsyncTask{"t1": {TaskID: "t1", Status: "running"}}); err != nil {
		t.Fatalf("SaveAsyncTasks: %v", err)
	}
	if ok, err := sm.FinishAsyncTask(ctx, "s1", AsyncTask{TaskID: "t2", Status: "success"}); err != nil || ok {
		t.Fatalf("unknown task: ok=%v err=%v, want false, nil", ok, err)
	}
	if ok, err := sm.FinishAsyncTask(ctx, "s1", AsyncTask{TaskID: "t1", Status: "success", Result: "done"}); err != nil || !ok {
		t.Fatalf("known task: ok=%v err=%v, want true, nil", ok, err)
	}

	// A fresh instance (a restart) reads the finished record from the row.
	tasks, err := newTestMySQLManager(t, db, table).AsyncTasks(ctx, "s1")
	if err != nil {
		t.Fatalf("AsyncTasks: %v", err)
	}
	if got := tasks["t1"]; got.Status != "success" || got.Result != "done" || len(tasks) != 1 {
		t.Fatalf("tasks after restart = %+v, want t1 success/done only", tasks)
	}
}

// A history save from an instance holding a stale task map must not put
// "running" back over a task another writer finished.
func TestMySQLIntegration_HistorySaveKeepsFinishedTask(t *testing.T) {
	db, table := mysqlTestDB(t)
	ctx := context.Background()
	parent := newTestMySQLManager(t, db, table)
	if err := parent.SaveAsyncTasks(ctx, "s1", map[string]AsyncTask{"t1": {TaskID: "t1", Status: "running"}}); err != nil {
		t.Fatalf("SaveAsyncTasks: %v", err)
	}

	worker := newTestMySQLManager(t, db, table)
	if ok, err := worker.FinishAsyncTask(ctx, "s1", AsyncTask{TaskID: "t1", Status: "success", Result: "done"}); err != nil || !ok {
		t.Fatalf("FinishAsyncTask: ok=%v err=%v", ok, err)
	}

	// parent still caches t1 as running.
	if err := parent.SaveHistory(ctx, "s1", []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}}); err != nil {
		t.Fatalf("SaveHistory: %v", err)
	}

	tasks, err := newTestMySQLManager(t, db, table).AsyncTasks(ctx, "s1")
	if err != nil {
		t.Fatalf("AsyncTasks: %v", err)
	}
	if got := tasks["t1"].Status; got != "success" {
		t.Fatalf("t1 status after a stale history save = %q, want success", got)
	}
}

func TestMySQLIntegration_FinishAfterDeleteDoesNotResurrect(t *testing.T) {
	db, table := mysqlTestDB(t)
	ctx := context.Background()
	sm := newTestMySQLManager(t, db, table)
	if err := sm.SaveAsyncTasks(ctx, "s1", map[string]AsyncTask{"t1": {TaskID: "t1", Status: "running"}}); err != nil {
		t.Fatalf("SaveAsyncTasks: %v", err)
	}
	if err := sm.Delete(ctx, "s1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if ok, err := sm.FinishAsyncTask(ctx, "s1", AsyncTask{TaskID: "t1", Status: "success"}); err != nil || ok {
		t.Fatalf("finish after delete: ok=%v err=%v, want false, nil", ok, err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE session_key = ?", "s1").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("deleted session has %d rows after finish, want 0", n)
	}
}

func TestMySQLIntegration_PendingRoundTrips(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "wait for it"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "check_async_task", Arguments: `{"task_id":"t1"}`}}},
		{Role: "tool", ToolCallID: "c1", Content: "still running", Pending: true},
	}
	for _, tc := range []struct {
		name     string
		appendOn bool
	}{{"json column", false}, {"append-only store", true}} {
		t.Run(tc.name, func(t *testing.T) {
			db, table := mysqlTestDB(t)
			ctx := context.Background()
			var opts []MySQLOption
			if tc.appendOn {
				store, err := NewMySQLAppendOnlyMessageStore(db, table+"_msgs")
				if err != nil {
					t.Fatalf("store: %v", err)
				}
				opts = append(opts, WithMySQLMessageStore(store))
			}
			if err := newTestMySQLManager(t, db, table, opts...).SaveHistory(ctx, "s1", msgs); err != nil {
				t.Fatalf("SaveHistory: %v", err)
			}
			got, err := newTestMySQLManager(t, db, table, opts...).History(ctx, "s1")
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			if len(got) != len(msgs) || !got[3].Pending || got[2].Pending {
				t.Fatalf("history after restart = %+v, want the tool message pending", got)
			}
		})
	}
}
