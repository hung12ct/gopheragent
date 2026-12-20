package mcptools

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// noContent stands in for an empty success result; some providers reject
// an empty tool result.
const noContent = "[no content]"

// mapResult converts a CallTool result. Text is capped at limit bytes; an
// isError result becomes an error carrying that same bounded text.
func mapResult(name string, res *mcp.CallToolResult, limit int) (tools.Result, error) {
	text, hasText, rich := renderContent(res.Content)
	if !hasText && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			text = joinLines(text, string(b))
		}
	}
	if text == "" {
		text = noContent
	}
	text = truncate(text, limit)
	if res.IsError {
		return tools.Result{}, fmt.Errorf("mcptools: %s: %s", name, text)
	}
	out := tools.Result{Text: text}
	if rich || res.StructuredContent != nil {
		out.Structured = res
	}
	return out, nil
}

// renderContent renders content blocks in order, one per line: text as-is,
// an embedded text resource as a "[resource <uri>]" header plus its text,
// everything else as a placeholder. hasText reports whether any non-empty
// text was rendered (an empty text block must not hide structured content),
// rich whether any non-text block was present.
func renderContent(content []mcp.Content) (text string, hasText, rich bool) {
	if len(content) == 1 {
		if c, ok := content[0].(*mcp.TextContent); ok {
			return c.Text, c.Text != "", false
		}
	}
	var b strings.Builder
	for i, c := range content {
		if i > 0 {
			b.WriteByte('\n')
		}
		rich = rich || !isText(c)
		switch c := c.(type) {
		case *mcp.TextContent:
			b.WriteString(c.Text)
			hasText = hasText || c.Text != ""
		case *mcp.EmbeddedResource:
			if c.Resource != nil && c.Resource.Text != "" {
				b.WriteString("[resource " + c.Resource.URI + "]\n")
				b.WriteString(c.Resource.Text)
				hasText = true
				continue
			}
			b.WriteString(placeholder(c))
		default:
			b.WriteString(placeholder(c))
		}
	}
	return b.String(), hasText, rich
}

func isText(c mcp.Content) bool {
	_, ok := c.(*mcp.TextContent)
	return ok
}

func joinLines(a, b string) string {
	if a == "" {
		return b
	}
	return a + "\n" + b
}

func placeholder(c mcp.Content) string {
	switch c := c.(type) {
	case *mcp.ImageContent:
		return "[image " + c.MIMEType + ", " + humanSize(len(c.Data)) + "]"
	case *mcp.AudioContent:
		return "[audio " + c.MIMEType + ", " + humanSize(len(c.Data)) + "]"
	case *mcp.EmbeddedResource:
		if c.Resource == nil {
			return "[resource]"
		}
		return "[resource " + c.Resource.URI + " " + c.Resource.MIMEType + "]"
	case *mcp.ResourceLink:
		return "[resource_link " + c.URI + "]"
	default:
		return "[unsupported content]"
	}
}

func humanSize(n int) string {
	switch {
	case n < 1<<10:
		return strconv.Itoa(n) + " B"
	case n < 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KB"
	default:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	}
}

// truncate cuts s to at most limit bytes on a rune boundary and appends a
// marker naming how much was dropped. A negative limit disables it.
func truncate(s string, limit int) string {
	if limit < 0 || len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n[truncated: " + strconv.Itoa(len(s)-cut) + " bytes omitted]"
}
