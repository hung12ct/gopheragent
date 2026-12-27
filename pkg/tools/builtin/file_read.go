package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// FileReadConfig tunes the read-only file_read tool registered via
// RegisterFileRead. Root is required; zero MaxBytes resolves to the
// 1 MiB default.
type FileReadConfig struct {
	// Root is the absolute directory paths must be contained within.
	// Relative paths in requests are resolved against Root.
	Root string
	// MaxBytes caps how many bytes a single Execute reads. 0 applies
	// the default of 1 MiB.
	MaxBytes int64
}

const fileReadName = "file_read"
const fileReadDescription = "Read the contents of a file from the local workspace. Paths are resolved relative to a fixed root directory; attempts to traverse outside root are rejected."

type fileReadArgs struct {
	Path   string `json:"path"             description:"File path to read, relative to the configured root directory."`
	Offset int64  `json:"offset,omitempty" description:"Optional byte offset to start reading from. Defaults to 0."`
	Length int64  `json:"length,omitempty" description:"Optional number of bytes to read. Capped by MaxBytes. Defaults to MaxBytes."`
}

// RegisterFileRead registers a read-only file tool sandboxed to
// cfg.Root. Every read is constrained to that directory: a path outside
// Root is rejected before the OS is touched, and a symbolic link is
// followed only while it stays inside Root (absolute links never are).
//
// Results are not cached: a cache key holds the arguments but not Root, so
// two agents sharing a cache would read each other's files.
//
// To pair this with a companion writer, gate that tool behind
// RequiresConfirmation=true rather than extending this registration.
func RegisterFileRead(reg tools.Registerer, cfg FileReadConfig) error {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 1 << 20
	}
	return tools.RegisterFunc(reg, fileReadName, fileReadDescription,
		func(ctx context.Context, args fileReadArgs) (tools.Result, error) {
			return executeFileRead(ctx, cfg, args)
		},
		tools.FuncToolOpts{ReadOnly: true})
}

// executeFileRead is the typed-arg body extracted so the
// RegisterFileRead closure captures only cfg and the sandbox /
// streaming logic stays independently testable.
func executeFileRead(_ context.Context, cfg FileReadConfig, args fileReadArgs) (tools.Result, error) {
	if strings.TrimSpace(args.Path) == "" {
		return tools.Result{}, fmt.Errorf("tools: path is required")
	}
	if cfg.Root == "" {
		return tools.Result{}, fmt.Errorf("tools: file_read has no Root configured")
	}

	absRoot, err := filepath.Abs(cfg.Root)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: invalid root: %w", err)
	}

	// Resolve the request path relative to root, then confirm it stays there.
	req := args.Path
	if !filepath.IsAbs(req) {
		req = filepath.Join(absRoot, req)
	}
	cleaned, err := filepath.Abs(filepath.Clean(req))
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: invalid path: %w", err)
	}
	rel, err := filepath.Rel(absRoot, cleaned)
	if err != nil || !filepath.IsLocal(rel) {
		return tools.Result{}, fmt.Errorf("tools: path %q is outside the configured root", args.Path)
	}

	// os.Root resolves links itself, so neither a link in the tree nor one
	// swapped in after the check above can lead outside.
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: open root: %w", err)
	}
	defer func() { _ = root.Close() }() // read-only; a close error cannot lose data

	info, err := root.Stat(rel)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: stat %q: %w", args.Path, err)
	}
	if info.IsDir() {
		return tools.Result{}, fmt.Errorf("tools: %q is a directory, not a file", args.Path)
	}

	f, err := root.Open(rel)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: open %q: %w", args.Path, err)
	}
	defer f.Close()

	if args.Offset > 0 {
		if _, err := f.Seek(args.Offset, io.SeekStart); err != nil {
			return tools.Result{}, fmt.Errorf("tools: seek: %w", err)
		}
	}

	limit := cfg.MaxBytes
	if args.Length > 0 && args.Length < limit {
		limit = args.Length
	}

	buf, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: read: %w", err)
	}
	truncated := info.Size()-args.Offset > int64(len(buf))

	envelope := map[string]any{
		"path":       args.Path,
		"size_bytes": info.Size(),
		"content":    string(buf),
		"truncated":  truncated,
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: marshal: %w", err)
	}
	return tools.Text(string(out)), nil
}
