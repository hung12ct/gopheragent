package history

import (
	"strings"
	"testing"
)

func TestNewMySQLSessionManagerWithOptions_InvalidTableName(t *testing.T) {
	cases := []struct {
		name  string
		table string
	}{
		{"empty", ""},
		{"leading digit", "1sessions"},
		{"semicolon injection", "sessions; DROP TABLE"},
		{"backtick", "`sessions`"},
		{"space", "my sessions"},
		{"quote", "sessions'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewMySQLSessionManagerWithOptions(nil, "", WithMySQLTableName(tc.table))
			if err == nil {
				t.Fatalf("expected error for invalid table name %q", tc.table)
			}
			if !strings.Contains(err.Error(), "invalid MySQL table name") {
				t.Errorf("expected invalid-table-name error, got: %v", err)
			}
		})
	}
}

func TestWithMySQLTableName_AppliesOption(t *testing.T) {
	var cfg mysqlOptions
	cfg.tableName = DefaultMySQLTableName
	WithMySQLTableName("boa_sessions")(&cfg)
	if cfg.tableName != "boa_sessions" {
		t.Errorf("expected tableName 'boa_sessions', got %q", cfg.tableName)
	}
}

func TestUpsertSessionSQL_HistorySaveLeavesTasks(t *testing.T) {
	for _, withMessages := range []bool{true, false} {
		q := upsertSessionSQL("s", withMessages, false)
		update := q[strings.Index(q, "ON DUPLICATE KEY UPDATE"):]
		if strings.Contains(update, "async_tasks") {
			t.Fatalf("history save overwrites async_tasks: %s", q)
		}
		if !strings.Contains(q, "(session_key, messages, behavior, async_tasks)") {
			t.Fatalf("new row must still get the task map: %s", q)
		}
		q = upsertSessionSQL("s", withMessages, true)
		if !strings.Contains(q[strings.Index(q, "ON DUPLICATE KEY UPDATE"):], "async_tasks = VALUES(async_tasks)") {
			t.Fatalf("task save must write async_tasks: %s", q)
		}
	}
}
