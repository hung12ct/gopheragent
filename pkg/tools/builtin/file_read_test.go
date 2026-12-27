package builtin

import (
	"context"
	"encoding/json"
	"fmt"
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
