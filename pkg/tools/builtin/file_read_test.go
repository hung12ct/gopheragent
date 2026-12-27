package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return p
}

// fileReadTool registers file_read with cfg and returns the registered
// tool for direct Execute() calls. Tests use this helper instead of
// hand-constructing a struct, matching the production pattern adopters
// follow (register-via-helper, look-up-by-name).
func fileReadTool(t *testing.T, cfg FileReadConfig) tools.Tool {
	t.Helper()
	reg := tools.NewRegistry()
	RegisterFileRead(reg, cfg)
	tl, ok := reg.Get(fileReadName)
	if !ok {
		t.Fatalf("file_read not registered")
	}
	return tl
}

func TestFileReadTool_ReadsFileWithinRoot(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "hello.txt", "hello world")
	tool := fileReadTool(t, FileReadConfig{Root: dir})

	out, err := tool.Execute(context.Background(), `{"path":"hello.txt"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var env struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
		SizeBytes int64  `json:"size_bytes"`
	}
	if err := json.Unmarshal([]byte(out.Text), &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if env.Content != "hello world" {
		t.Fatalf("content mismatch: %q", env.Content)
	}
	if env.Truncated {
		t.Fatal("unexpected truncation")
	}
	if env.SizeBytes != int64(len("hello world")) {
		t.Fatalf("size mismatch: %d", env.SizeBytes)
	}
}

func TestFileReadTool_RejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	// create a sibling directory with a secret file OUTSIDE the root
	parent := filepath.Dir(dir)
	secretPath := filepath.Join(parent, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("nope"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(secretPath) })

	tool := fileReadTool(t, FileReadConfig{Root: dir})
	_, err := tool.Execute(context.Background(), `{"path":"../secret.txt"}`)
	if err == nil {
		t.Fatal("expected error for path traversal, got nil")
	}
	if !strings.Contains(err.Error(), "outside") {
		t.Fatalf("expected 'outside' in error, got %v", err)
	}
}

func TestFileReadTool_RejectsAbsolutePathOutsideRoot(t *testing.T) {
	dir := t.TempDir()
	tool := fileReadTool(t, FileReadConfig{Root: dir})
	req := fmt.Sprintf(`{"path":%q}`, "/etc/passwd")
	_, err := tool.Execute(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for absolute out-of-root path")
	}
}

func TestFileReadTool_OffsetAndLength(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "a.txt", "0123456789")
	tool := fileReadTool(t, FileReadConfig{Root: dir})

	out, err := tool.Execute(context.Background(), `{"path":"a.txt","offset":3,"length":4}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var env struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	_ = json.Unmarshal([]byte(out.Text), &env)
	if env.Content != "3456" {
		t.Fatalf("content mismatch: %q", env.Content)
	}
	if !env.Truncated {
		t.Fatalf("should have flagged truncation: %+v", env)
	}
}

func TestFileReadTool_ErrorsOnDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tool := fileReadTool(t, FileReadConfig{Root: dir})
	_, err := tool.Execute(context.Background(), `{"path":"sub"}`)
	if err == nil {
		t.Fatal("expected error for directory target")
	}
}

func TestFileReadTool_ErrorsOnMissingPath(t *testing.T) {
	dir := t.TempDir()
	tool := fileReadTool(t, FileReadConfig{Root: dir})
	_, err := tool.Execute(context.Background(), `{"path":""}`)
	if err == nil {
		t.Fatal("expected error for empty path")
	}
}

// Another file_read with a different root takes the same arguments, so a
// shared result cache would answer for the wrong root.
func TestFileReadTool_NotCacheable(t *testing.T) {
	if fileReadTool(t, FileReadConfig{Root: t.TempDir()}).Descriptor().Cacheable {
		t.Fatal("file_read must not be cached by its arguments alone")
	}
}

func TestFileReadTool_AbsolutePathInsideRoot(t *testing.T) {
	dir := t.TempDir()
	p := writeTempFile(t, dir, "a.txt", "inside")
	out, err := fileReadTool(t, FileReadConfig{Root: dir}).Execute(context.Background(), fmt.Sprintf(`{"path":%q}`, p))
	if err != nil || !strings.Contains(out.Text, "inside") {
		t.Fatalf("out = %q, err = %v", out.Text, err)
	}
}

func TestFileReadTool_Symlinks(t *testing.T) {
	outside := t.TempDir()
	writeTempFile(t, outside, "secret.txt", "top secret")
	root := t.TempDir()
	writeTempFile(t, root, "real.txt", "inside")
	for link, target := range map[string]string{
		"file":  filepath.Join(outside, "secret.txt"),
		"dir":   outside,
		"local": "real.txt",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	tool := fileReadTool(t, FileReadConfig{Root: root})

	for _, p := range []string{"file", "dir/secret.txt"} {
		if out, err := tool.Execute(context.Background(), fmt.Sprintf(`{"path":%q}`, p)); err == nil {
			t.Errorf("%s: read outside the root: %s", p, out.Text)
		}
	}
	out, err := tool.Execute(context.Background(), `{"path":"local"}`)
	if err != nil || !strings.Contains(out.Text, "inside") {
		t.Fatalf("link inside the root: out = %q, err = %v", out.Text, err)
	}
}

type fileReadEnvelope struct {
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
	NextOffset int64  `json:"next_offset"`
	NextLine   int    `json:"next_line"`
}

func readFileArgs(t *testing.T, tool tools.Tool, args string) (fileReadEnvelope, error) {
	t.Helper()
	var env fileReadEnvelope
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		return env, err
	}
	if err := json.Unmarshal([]byte(out.Text), &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	return env, nil
}

// Following next_offset must rebuild the file whatever the limit cuts.
func TestFileReadTool_ByteLimitKeepsCharactersWhole(t *testing.T) {
	dir := t.TempDir()
	const text = "Tiếng Việt 😀 hết"
	writeTempFile(t, dir, "vi.txt", text)
	for limit := int64(4); limit <= int64(len(text)); limit++ {
		tool := fileReadTool(t, FileReadConfig{Root: dir, MaxBytes: limit})
		var got string
		env := fileReadEnvelope{Truncated: true}
		for env.Truncated {
			var err error
			if env, err = readFileArgs(t, tool, fmt.Sprintf(`{"path":"vi.txt","offset":%d}`, env.NextOffset)); err != nil {
				t.Fatal(err)
			}
			if strings.ContainsRune(env.Content, '\uFFFD') {
				t.Fatalf("limit %d cut a character: %q", limit, env.Content)
			}
			got += env.Content
		}
		if got != text {
			t.Fatalf("limit %d: got %q", limit, got)
		}
	}
	// Too short for even one character, the read must still move on.
	env, err := readFileArgs(t, fileReadTool(t, FileReadConfig{Root: dir}), `{"path":"vi.txt","offset":2,"length":1}`)
	if err != nil || env.NextOffset != 3 {
		t.Fatalf("got %+v, %v", env, err)
	}
}

func TestFileReadTool_Lines(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "f.txt", "one\ntwo\n\nfour")
	long := strings.Repeat("x", 10_000) // longer than the reader's buffer
	writeTempFile(t, dir, "long.txt", long+"\nend\n")
	for _, tt := range []struct {
		args string
		max  int64
		want string
		next int   // next_line
		off  int64 // next_offset
	}{
		{`"path":"f.txt","start_line":1`, 0, "     1\tone\n     2\ttwo\n     3\t\n     4\tfour", 0, 0},
		{`"path":"f.txt","start_line":2,"end_line":3,"offset":0,"length":0`, 0, "     2\ttwo\n     3\t\n", 4, 0},
		{`"path":"f.txt","end_line":4`, 0, "     1\tone\n     2\ttwo\n     3\t\n     4\tfour", 0, 0},
		{`"path":"f.txt","start_line":1`, 25, "     1\tone\n     2\ttwo\n", 3, 0},
		{`"path":"long.txt","start_line":1`, 0, "     1\t" + long + "\n     2\tend\n", 0, 0},
		{`"path":"long.txt","start_line":2`, 0, "     2\tend\n", 0, 0},
		{`"path":"long.txt","start_line":1`, 10, "     1\txxx", 0, 3},
		{`"path":"f.txt","start_line":2`, 9, "     2\ttw", 0, 6},
		{`"path":"f.txt","start_line":4`, 9, "     4\tfo", 0, 11},
		{`"path":"f.txt","start_line":2`, 5, "     ", 0, 4},
	} {
		env, err := readFileArgs(t, fileReadTool(t, FileReadConfig{Root: dir, MaxBytes: tt.max}), "{"+tt.args+"}")
		if err != nil {
			t.Fatalf("%s: %v", tt.args, err)
		}
		if env.Content != tt.want || env.NextLine != tt.next || env.NextOffset != tt.off || env.Truncated != (tt.next > 0 || tt.off > 0) {
			t.Errorf("%s max %d: got %.80q line %d offset %d truncated %v, want line %d offset %d", tt.args, tt.max, env.Content, env.NextLine, env.NextOffset, env.Truncated, tt.next, tt.off)
		}
	}
	tool := fileReadTool(t, FileReadConfig{Root: dir})
	for args, want := range map[string]string{
		`"start_line":9`:              "has 4 lines",
		`"start_line":3,"end_line":2`: "before",
		`"start_line":-1`:             "count from 1",
		`"start_line":1,"length":5`:   "not both",
	} {
		if _, err := readFileArgs(t, tool, `{"path":"f.txt",`+args+`}`); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to say %q", args, err, want)
		}
	}
}

func TestFileReadTool_HugeMaxBytes(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "f.txt", "hello")
	env, err := readFileArgs(t, fileReadTool(t, FileReadConfig{Root: dir, MaxBytes: math.MaxInt64}), `{"path":"f.txt"}`)
	if err != nil || env.Content != "hello" || env.Truncated {
		t.Fatalf("got %+v, %v", env, err)
	}
}
