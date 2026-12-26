package history

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// eachMySQLMode runs f with messages in the JSON column, in the append-only
// store and in a store outside the database. open returns a new manager over the same tables, as
// another process would have.
func eachMySQLMode(t *testing.T, f func(t *testing.T, db *sql.DB, table string, open func() *MySQLSessionManager)) {
	for _, mode := range []string{"json column", "append-only store", "custom store"} {
		t.Run(mode, func(t *testing.T) {
			db, table := mysqlTestDB(t)
			custom := newFakeMessageStore()
			f(t, db, table, func() *MySQLSessionManager {
				var opts []MySQLOption
				switch mode {
				case "append-only store":
					opts = append(opts, WithMySQLMessageStore(newTestMessageStore(t, db, table)))
				case "custom store":
					opts = append(opts, WithMySQLMessageStore(custom))
				}
				return newTestMySQLManager(t, db, table, opts...)
			})
		})
	}
}

func newTestMessageStore(t *testing.T, db *sql.DB, table string) *MySQLAppendOnlyMessageStore {
	t.Helper()
	store, err := NewMySQLAppendOnlyMessageStore(db, table+"_msgs")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return store
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func mustSave(t *testing.T, sm *MySQLSessionManager, key string, contents ...string) {
	t.Helper()
	msgs := []Message{{Role: "system", Content: "sys"}}
	for _, c := range contents {
		msgs = append(msgs, Message{Role: "user", Content: c})
	}
	if err := sm.SaveHistory(context.Background(), key, msgs); err != nil {
		t.Fatalf("SaveHistory(%q): %v", key, err)
	}
}

// wantHistory checks the contents after the system prompt.
func wantHistory(t *testing.T, sm *MySQLSessionManager, key string, contents ...string) {
	t.Helper()
	msgs, err := sm.History(context.Background(), key)
	if err != nil {
		t.Fatalf("History(%q): %v", key, err)
	}
	got := make([]string, 0, len(msgs))
	for i, m := range msgs {
		if i == 0 && m.Role == "system" {
			continue
		}
		got = append(got, m.Content)
	}
	if len(msgs) == 0 || msgs[0].Role != "system" || strings.Join(got, "|") != strings.Join(contents, "|") {
		t.Fatalf("History(%q) = %+v, want the prompt and %q", key, msgs, contents)
	}
}

func TestMySQLIntegration_TwoInstancesSeeEachOther(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		a, b := open(), open()
		mustSave(t, a, "s", "1")
		wantHistory(t, b, "s", "1")
		mustSave(t, b, "s", "1", "2", "3")
		wantHistory(t, a, "s", "1", "2", "3")
		mustSave(t, a, "s", "1", "x") // shorter, by the instance that never saw 3 saved
		wantHistory(t, b, "s", "1", "x")
	})
}

func TestMySQLIntegration_ReadFailureIsAnError(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, db *sql.DB, table string, open func() *MySQLSessionManager) {
		mustSave(t, open(), "s", "1")
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if got, err := open().History(cancelled, "s"); err == nil {
			t.Fatalf("History on a failed query = %+v, want an error", got)
		}
		if got, err := open().AsyncTasks(cancelled, "s"); err == nil {
			t.Fatalf("AsyncTasks on a failed query = %+v, want an error", got)
		}
		// Without messages in a store, the column is what History reads.
		if store := open().MessageStore; store != nil {
			if err := store.Delete(context.Background(), "s"); err != nil {
				t.Fatal(err)
			}
		}
		mustExec(t, db, "UPDATE "+table+` SET messages = '{"not":"a history"}' WHERE session_key = 's'`)
		if got, err := open().History(context.Background(), "s"); err == nil {
			t.Fatalf("History of an undecodable row = %+v, want an error", got)
		}
	})
}

func TestMySQLIntegration_EditOfAnEarlierMessageIsStored(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		sm := open()
		mustSave(t, sm, "s", "1", "2", "3")
		mustSave(t, sm, "s", "edited", "2", "3", "4")
		wantHistory(t, open(), "s", "edited", "2", "3", "4")
	})
}

func TestMySQLIntegration_QueryCountsMessages(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, db *sql.DB, table string, open func() *MySQLSessionManager) {
		sm := open()
		mustSave(t, sm, "a", "1", "2")
		mustSave(t, sm, "b", "1")
		mustExec(t, db, "INSERT INTO "+table+" (session_key, messages) VALUES ('c', 'null')")
		wantHistory(t, sm, "c")
		metas, err := sm.Query(context.Background(), "", SessionQueryOpts{OrderBy: SessionMetaOrderKey})
		if err != nil || len(metas) != 3 {
			t.Fatalf("Query = %+v, %v", metas, err)
		}
		if metas[0].MessageCount != 3 || metas[1].MessageCount != 2 || metas[2].MessageCount != 0 {
			t.Fatalf("counts = %d, %d, %d; want 3, 2, 0", metas[0].MessageCount, metas[1].MessageCount, metas[2].MessageCount)
		}
	})
}

func TestMySQLIntegration_PurgeDropsMessages(t *testing.T) {
	ctx := context.Background()
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		sm := open()
		mustSave(t, sm, "gone", "1", "2", "3")
		mustSave(t, sm, "kept", "1")
		if err := sm.SoftDelete(ctx, "gone"); err != nil {
			t.Fatal(err)
		}
		if n, err := sm.PurgeDeletedBefore(ctx, time.Now().Add(48*time.Hour)); err != nil || n != 1 {
			t.Fatalf("PurgeDeletedBefore = %d, %v; want 1", n, err)
		}
		if sm.MessageStore != nil {
			if left, err := sm.MessageStore.Load(ctx, "gone"); err != nil || len(left) != 0 {
				t.Fatalf("purged session left %d messages, %v", len(left), err)
			}
		}
		mustSave(t, open(), "gone", "new")
		wantHistory(t, open(), "gone", "new")
		wantHistory(t, open(), "kept", "1")
	})
}

// Rows of a session purged by an older version must not follow a new
// session under the same key.
func TestMySQLIntegration_SaveReplacesOrphanRows(t *testing.T) {
	db, table := mysqlTestDB(t)
	store := newTestMessageStore(t, db, table)
	for i := range 4 {
		mustExec(t, db, "INSERT INTO "+table+`_msgs (session_key, idx, payload) VALUES ('s', ?, '{"role":"user","content":"orphan"}')`, i)
	}
	sm := newTestMySQLManager(t, db, table, WithMySQLMessageStore(store))
	wantHistory(t, sm, "s")
	mustSave(t, sm, "s", "new")
	wantHistory(t, sm, "s", "new")
}

// A failed second write must take the first one with it.
func TestMySQLIntegration_WritesAreAtomic(t *testing.T) {
	ctx := context.Background()
	db, table := mysqlTestDB(t)
	sm := newTestMySQLManager(t, db, table, WithMySQLMessageStore(newTestMessageStore(t, db, table)))
	mustSave(t, sm, "s", "1", "2")
	mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER %s_u BEFORE UPDATE ON %s FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'no'`, table, table))
	mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER %s_d BEFORE DELETE ON %s FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'no'`, table, table))
	if err := sm.SaveHistory(ctx, "s", []Message{{Role: "user", Content: "half"}}); err == nil {
		t.Fatal("SaveHistory: want the trigger's error")
	}
	if err := sm.Delete(ctx, "s"); err == nil {
		t.Fatal("Delete: want the trigger's error")
	}
	wantHistory(t, sm, "s", "1", "2")
}

func TestMySQLIntegration_OnlySavesMoveASessionUp(t *testing.T) {
	ctx := context.Background()
	eachMySQLMode(t, func(t *testing.T, db *sql.DB, table string, open func() *MySQLSessionManager) {
		sm := open()
		for _, k := range []string{"a", "b", "c"} {
			mustSave(t, sm, k, "1")
		}
		keys := func() string {
			t.Helper()
			metas, err := sm.Query(ctx, "", SessionQueryOpts{})
			if err != nil {
				t.Fatal(err)
			}
			var ks []string
			for _, m := range metas {
				ks = append(ks, m.Key)
			}
			return strings.Join(ks, "")
		}
		if got := keys(); got != "cba" {
			t.Fatalf("sessions saved within a second list as %q, want cba", got)
		}
		mustExec(t, db, "UPDATE "+table+" SET updated_at = '2020-01-01' WHERE session_key = 'a'")
		for name, err := range map[string]error{
			"SetTitle":              sm.SetTitle(ctx, "a", "t"),
			"SoftDelete":            sm.SoftDelete(ctx, "a"),
			"Restore":               sm.Restore(ctx, "a"),
			"SaveAsyncTasks":        sm.SaveAsyncTasks(ctx, "a", map[string]AsyncTask{"t": {TaskID: "t"}}),
			"UpdateBehaviorSummary": sm.UpdateBehaviorSummary("a", "p"),
		} {
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if _, err := sm.FinishAsyncTask(ctx, "a", AsyncTask{TaskID: "t", Status: "success"}); err != nil {
			t.Fatal(err)
		}
		if got := keys(); got != "cba" {
			t.Fatalf("after renaming a: %q, want cba", got)
		}
		mustSave(t, sm, "a", "1", "2")
		if got := keys(); got != "acb" {
			t.Fatalf("after saving a: %q, want acb", got)
		}
	})
}

func TestMySQLIntegration_KeysCompareByByte(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		sm := open()
		for _, k := range []string{"Bob", "bob", "bo", "bó"} {
			mustSave(t, sm, k, k)
		}
		for _, k := range []string{"Bob", "bob", "bo", "bó"} {
			wantHistory(t, sm, k, k)
		}
	})
}

func TestMySQLIntegration_QueryPrefixIsLiteral(t *testing.T) {
	db, table := mysqlTestDB(t)
	db.SetMaxOpenConns(1)
	mustExec(t, db, "SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES')")
	sm := newTestMySQLManager(t, db, table)
	for _, k := range []string{"u1_a", "u1xa", "50%", "505", `w\o`, "hey!x"} {
		mustSave(t, sm, k, "1")
	}
	for prefix, want := range map[string]string{"u1_": "u1_a", "50%": "50%", `w\`: `w\o`, "hey!": "hey!x"} {
		metas, err := sm.Query(context.Background(), prefix, SessionQueryOpts{})
		if err != nil || len(metas) != 1 || metas[0].Key != want {
			t.Errorf("Query(%q) = %+v, %v; want %q", prefix, metas, err, want)
		}
	}
}

func TestMySQLIntegration_StoreAdoptsColumnHistory(t *testing.T) {
	db, table := mysqlTestDB(t)
	mustSave(t, newTestMySQLManager(t, db, table), "s", "1", "2")
	sm := newTestMySQLManager(t, db, table, WithMySQLMessageStore(newTestMessageStore(t, db, table)))
	wantHistory(t, sm, "s", "1", "2")
	if metas, err := sm.Query(context.Background(), "", SessionQueryOpts{}); err != nil || metas[0].MessageCount != 3 {
		t.Fatalf("Query = %+v, %v; want 3 messages", metas, err)
	}
	mustSave(t, sm, "s", "1", "2", "3")
	wantHistory(t, sm, "s", "1", "2", "3")
	var column string
	if err := db.QueryRow("SELECT messages FROM " + table + " WHERE session_key = 's'").Scan(&column); err != nil || column != "[]" {
		t.Fatalf("messages column = %q, %v; want it emptied by the save", column, err)
	}
}

// v0.51.0 and before kept a session's old messages in the column after it moved
// to a store. The store's are the newer ones.
func TestMySQLIntegration_StoreWinsOverStaleColumn(t *testing.T) {
	db, table := mysqlTestDB(t)
	mustSave(t, newTestMySQLManager(t, db, table), "s", "stale 1", "stale 2", "stale 3")
	store := newTestMessageStore(t, db, table)
	mustExec(t, db, "INSERT INTO "+table+`_msgs (session_key, idx, payload) VALUES
		('s', 0, '{"role":"system","content":"sys"}'), ('s', 1, '{"role":"user","content":"new"}')`)
	sm := newTestMySQLManager(t, db, table, WithMySQLMessageStore(store))
	wantHistory(t, sm, "s", "new")
	if metas, err := sm.Query(context.Background(), "", SessionQueryOpts{}); err != nil || metas[0].MessageCount != 2 {
		t.Fatalf("Query = %+v, %v; want 2 messages", metas, err)
	}
	mustSave(t, sm, "s", "new", "newer")
	wantHistory(t, sm, "s", "new", "newer")
}

func TestMySQLIntegration_ProfileIsWrittenAtOnce(t *testing.T) {
	ctx := context.Background()
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		sm := open()
		mustSave(t, sm, "s", "1")
		if err := sm.UpdateBehaviorSummary("s", "likes Go"); err != nil {
			t.Fatal(err)
		}
		if got := promptOf(t, open(), "s"); got != composeSystemPrompt("sys", "", "likes Go") {
			t.Fatalf("first read after a restart: %q", got)
		}
		mustSave(t, sm, "s", "1", "2")
		fork, err := sm.Fork(ctx, "s", 2)
		if err != nil {
			t.Fatal(err)
		}
		wantHistory(t, open(), fork, "1")
		if got := promptOf(t, open(), fork); !strings.Contains(got, "likes Go") {
			t.Fatalf("fork lost the profile: %q", got)
		}
		_ = sm.Delete(ctx, "s")
		_ = sm.UpdateBehaviorSummary("s", "late")
		if got := promptOf(t, open(), "s"); got != "sys" {
			t.Fatalf("profile came back after Delete: %q", got)
		}
		if _, err := sm.Fork(ctx, "s", 1); err == nil {
			t.Fatal("fork of a deleted session: want an error")
		}
	})
}

// Tables created by v0.51.0 and before keep working and gain the new columns.
func TestMySQLIntegration_UpgradesOldTables(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, db *sql.DB, table string, open func() *MySQLSessionManager) {
		mustExec(t, db, `CREATE TABLE `+table+` (
			session_key VARCHAR(255) PRIMARY KEY, messages JSON NOT NULL, behavior TEXT, async_tasks JSON,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP)`)
		mustExec(t, db, `CREATE TABLE `+table+`_msgs (
			session_key VARCHAR(255) NOT NULL, idx INT UNSIGNED NOT NULL, payload JSON NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY (session_key, idx),
			INDEX idx_session_created (session_key, created_at))`)
		mustExec(t, db, "INSERT INTO "+table+` (session_key, messages, behavior, async_tasks) VALUES ('s', '[]', 'p', 'null')`)
		switch store := open().MessageStore.(type) {
		case *fakeMessageStore:
			_ = store.Save(context.Background(), "s", []Message{{Role: "system", Content: "old"}, {Role: "user", Content: "1"}})
		case *MySQLAppendOnlyMessageStore:
			mustExec(t, db, "INSERT INTO "+table+`_msgs (session_key, idx, payload) VALUES
				('s', 0, '{"role":"system","content":"old"}'), ('s', 1, '{"role":"user","content":"1"}')`)
		default:
			mustExec(t, db, "UPDATE "+table+` SET messages = '[{"role":"system","content":"old"},{"role":"user","content":"1"}]'`)
		}
		open() // a second start migrates nothing
		sm := open()
		wantHistory(t, sm, "s", "1")
		if tasks, err := sm.AsyncTasks(context.Background(), "s"); err != nil || len(tasks) != 0 {
			t.Fatalf("AsyncTasks = %+v, %v", tasks, err)
		}
		mustSave(t, sm, "s", "1", "2")
		wantHistory(t, open(), "s", "1", "2")
		if got := promptOf(t, open(), "s"); !strings.Contains(got, "]: p\n") {
			t.Fatalf("profile lost: %q", got)
		}
	})
}

func TestMySQLIntegration_KeepsCompactionHead(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		ctx := context.Background()
		sm := open()
		if err := sm.SaveHistory(ctx, "s", compactionHeadHistory()); err != nil {
			t.Fatal(err)
		}
		msgs, err := sm.History(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		checkCompactionHeadKept(t, msgs, "sys")
		fork, err := sm.Fork(ctx, "s", 2)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := sm.History(ctx, fork); err != nil || len(got) != 2 || got[1].Compaction == nil {
			t.Fatalf("fork at 2 = %+v, %v; want the prompt and the record", got, err)
		}
		// Saving what History returned shifts every stored index by one.
		if err := sm.SaveHistory(ctx, "s", msgs[:2]); err != nil {
			t.Fatal(err)
		}
		if got, err := open().History(ctx, "s"); err != nil || len(got) != 2 || got[1].Compaction == nil {
			t.Fatalf("after a shorter save = %+v, %v; want the prompt and the record", got, err)
		}
	})
}

func TestMySQLIntegration_LargeHistoryRoundTrips(t *testing.T) {
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		contents := make([]string, 1200)
		for i := range contents {
			contents[i] = fmt.Sprint(i)
		}
		contents[700] = strings.Repeat("x", 3<<20)
		mustSave(t, open(), "s", contents...)
		wantHistory(t, open(), "s", contents...)
	})
}

// Saves, deletes and purges of neighboring keys must not deadlock, and
// every history read back must be one that was saved whole.
func TestMySQLIntegration_ConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	eachMySQLMode(t, func(t *testing.T, _ *sql.DB, _ string, open func() *MySQLSessionManager) {
		managers := []*MySQLSessionManager{open(), open()}
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sm := managers[w%2]
				for i := range 30 {
					key := fmt.Sprintf("k%d", (w+i)%4)
					n := 1 + (w*7+i)%9
					msgs := make([]Message, n)
					for j := range msgs {
						msgs[j] = Message{Role: "user", Content: fmt.Sprintf("%d-%d of %d", w, i, n)}
					}
					var err error
					switch i % 6 {
					case 4:
						err = sm.Delete(ctx, key)
					case 5:
						if err = sm.SoftDelete(ctx, key); err == nil {
							_, err = sm.PurgeDeletedBefore(ctx, time.Now().Add(48*time.Hour))
						}
					default:
						err = sm.SaveHistory(ctx, key, msgs)
					}
					if err != nil {
						t.Errorf("writer %d step %d: %v", w, i, err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if managers[0].MessageStore != nil && managers[0].txStore() == nil {
			return // two stores without a common transaction promise no more
		}
		for k := range 4 {
			got, err := managers[0].History(ctx, fmt.Sprintf("k%d", k))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range got {
				if m.Role == "user" && (m.Content != got[0].Content || !strings.HasSuffix(m.Content, fmt.Sprintf("of %d", len(got)))) {
					t.Fatalf("k%d mixes two saves: %+v", k, got)
				}
			}
		}
	})
}
