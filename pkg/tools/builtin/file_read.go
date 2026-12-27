package builtin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/hung12ct/gopheragent/internal/textcut"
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
const fileReadDescription = "Read the contents of a file from the local workspace. Paths are resolved relative to a fixed root directory; attempts to traverse outside root are rejected. Pass start_line to get numbered lines, as for citing code. When truncated is true, continue with offset set to next_offset, or start_line set to next_line, whichever is returned."

type fileReadArgs struct {
	Path   string `json:"path"             description:"File path to read, relative to the configured root directory."`
	Offset int64  `json:"offset,omitempty" description:"Optional byte offset to start reading from. Defaults to 0."`
	Length int64  `json:"length,omitempty" description:"Optional number of bytes to read. Capped by MaxBytes. Defaults to MaxBytes."`

	StartLine int `json:"start_line,omitempty" description:"Read by line instead of by byte, from this line on (the first is 1). Each line comes back prefixed with its number and a tab. Do not combine with offset or length."`
	EndLine   int `json:"end_line,omitempty"   description:"Last line to read, inclusive. Defaults to the end of the file. Do not combine with offset or length."`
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
	cfg.MaxBytes = min(cfg.MaxBytes, math.MaxInt64-1) // one byte more is read
	return tools.RegisterFunc(reg, fileReadName, fileReadDescription,
		func(ctx context.Context, args fileReadArgs) (tools.Result, error) {
			return executeFileRead(ctx, cfg, args)
		},
		tools.FuncToolOpts{ReadOnly: true})
}

// executeFileRead is the typed-arg body extracted so the
// RegisterFileRead closure captures only cfg and the sandbox /
// streaming logic stays independently testable.
func executeFileRead(ctx context.Context, cfg FileReadConfig, args fileReadArgs) (tools.Result, error) {
	if strings.TrimSpace(args.Path) == "" {
		return tools.Result{}, fmt.Errorf("tools: path is required")
	}
	if cfg.Root == "" {
		return tools.Result{}, fmt.Errorf("tools: file_read has no Root configured")
	}
	if err := args.checkRange(); err != nil {
		return tools.Result{}, err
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

	envelope := map[string]any{
		"path":       args.Path,
		"size_bytes": info.Size(),
	}
	if args.byLine() {
		err = readLines(ctx, f, cfg.MaxBytes, args, envelope)
	} else {
		err = readBytes(f, cfg.MaxBytes, args, envelope)
	}
	if err != nil {
		return tools.Result{}, err
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: marshal: %w", err)
	}
	return tools.Text(string(out)), nil
}

func (a *fileReadArgs) byLine() bool { return a.StartLine != 0 || a.EndLine != 0 }

// checkRange refuses a range that means nothing. Zero is unset throughout:
// models fill in optional numbers with it.
func (a *fileReadArgs) checkRange() error {
	switch {
	case !a.byLine():
		return nil
	case a.Offset != 0 || a.Length != 0:
		return errors.New("tools: use either start_line/end_line or offset/length, not both")
	case a.StartLine < 0 || a.EndLine < 0:
		return errors.New("tools: start_line and end_line count from 1")
	case a.EndLine != 0 && a.EndLine < a.StartLine:
		return fmt.Errorf("tools: end_line %d is before start_line %d", a.EndLine, a.StartLine)
	}
	return nil
}

// readBytes fills envelope with the byte range args asks for.
func readBytes(f io.ReadSeeker, limit int64, args fileReadArgs, envelope map[string]any) error {
	if args.Offset > 0 {
		if _, err := f.Seek(args.Offset, io.SeekStart); err != nil {
			return fmt.Errorf("tools: seek: %w", err)
		}
	}
	if args.Length > 0 && args.Length < limit {
		limit = args.Length
	}
	// One byte more than asked tells whether the file goes on.
	buf, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return fmt.Errorf("tools: read: %w", err)
	}
	truncated := int64(len(buf)) > limit
	if truncated {
		buf = buf[:limit]
		// A limit inside the only character leaves nothing to trim to; the
		// broken bytes then at least move the reader on.
		if whole := textcut.TrimPartialRune(buf); len(whole) > 0 {
			buf = whole
		}
		envelope["next_offset"] = max(args.Offset, 0) + int64(len(buf))
	}
	envelope["content"], envelope["truncated"] = string(buf), truncated
	return nil
}

// readLines fills envelope with the lines args asks for, each prefixed with
// its number, stopping before the line that would pass limit. A first line
// that alone passes it is cut, and next_offset then says where, for the rest
// to be read by byte.
func readLines(ctx context.Context, f io.Reader, limit int64, args fileReadArgs, envelope map[string]any) error {
	var (
		r         = bufio.NewReader(f)
		out       []byte
		line      = 1
		head      = 0        // where the current line starts in out
		pos       = int64(0) // bytes read from f
		open      = false    // the current line has begun
		truncated = false
	)
	for {
		chunk, err := r.ReadSlice('\n') // a long line comes in several
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
			return fmt.Errorf("tools: read: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("tools: read: %w", err)
		}
		if len(chunk) == 0 {
			break // the end of the file
		}
		if args.EndLine > 0 && line > args.EndLine {
			envelope["next_line"], truncated = line, true
			break
		}
		pos += int64(len(chunk))
		if line >= args.StartLine {
			if !open {
				head = len(out)
				out = fmt.Appendf(out, "%6d\t", line)
			}
			out = append(out, chunk...)
			if int64(len(out)) > limit {
				truncated = true
				if head > 0 {
					envelope["next_line"], out = line, out[:head]
					break
				}
				whole := len(out)
				out = textcut.TrimPartialRune(out[:limit])
				// A limit below the line's prefix leaves none of the line.
				lineStart := pos - int64(whole-len(fmt.Sprintf("%6d\t", line)))
				envelope["next_offset"] = max(lineStart, pos-int64(whole-len(out)))
				break
			}
		}
		open = chunk[len(chunk)-1] != '\n'
		if !open {
			line++
		}
	}
	if len(out) == 0 && !truncated && args.StartLine > 1 {
		if !open {
			line--
		}
		return fmt.Errorf("tools: start_line %d is past the end of the file, which has %d lines", args.StartLine, line)
	}
	envelope["content"], envelope["truncated"] = string(out), truncated
	return nil
}
