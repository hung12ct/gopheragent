package mcptools

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMapResult(t *testing.T) {
	png := &mcp.ImageContent{MIMEType: "image/png", Data: make([]byte, 2048)}
	tests := []struct {
		name           string
		res            *mcp.CallToolResult
		limit          int
		wantText       string
		wantErr        string
		wantStructured bool
	}{
		{name: "text", res: textResult("hi"), limit: -1, wantText: "hi"},
		{name: "text blocks joined", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "a"}, &mcp.TextContent{Text: "b"}}},
			limit: -1, wantText: "a\nb"},
		{name: "image only", res: &mcp.CallToolResult{Content: []mcp.Content{png}}, limit: -1,
			wantText: "[image image/png, 2.0 KB]", wantStructured: true},
		{name: "text and audio", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "see"}, &mcp.AudioContent{MIMEType: "audio/wav", Data: []byte("abc")}}},
			limit: -1, wantText: "see\n[audio audio/wav, 3 B]", wantStructured: true},
		{name: "embedded text resource inline", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///a.txt", MIMEType: "text/plain", Text: "body"}}}, StructuredContent: map[string]any{"n": 1}},
			limit: -1, wantText: "[resource file:///a.txt]\nbody", wantStructured: true},
		{name: "embedded text resource truncated", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "u", Text: "abcdefgh"}}}},
			limit: 10, wantText: "[resource \n[truncated: 11 bytes omitted]", wantStructured: true},
		{name: "embedded blob resource", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///a.bin", MIMEType: "application/octet-stream", Blob: []byte{1}}}}},
			limit: -1, wantText: "[resource file:///a.bin application/octet-stream]", wantStructured: true},
		{name: "image plus structured keeps placeholder", res: &mcp.CallToolResult{Content: []mcp.Content{png}, StructuredContent: map[string]any{"n": 1}},
			limit: -1, wantText: "[image image/png, 2.0 KB]\n{\"n\":1}", wantStructured: true},
		{name: "resource link", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.ResourceLink{URI: "https://x/y"}}},
			limit: -1, wantText: "[resource_link https://x/y]", wantStructured: true},
		{name: "structured content only", res: &mcp.CallToolResult{StructuredContent: map[string]any{"n": 1}}, limit: -1,
			wantText: `{"n":1}`, wantStructured: true},
		{name: "structured content with text keeps text", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "1"}}, StructuredContent: map[string]any{"n": 1}},
			limit: -1, wantText: "1", wantStructured: true},
		{name: "empty text does not hide structured content", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{}}, StructuredContent: map[string]any{"n": 1}},
			limit: -1, wantText: `{"n":1}`, wantStructured: true},
		{name: "no content", res: &mcp.CallToolResult{}, limit: -1, wantText: noContent},
		{name: "multibyte truncation", res: textResult("héllo"), limit: 2, wantText: "h\n[truncated: 5 bytes omitted]"},
		{name: "isError text", res: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "boom"}}, IsError: true},
			limit: -1, wantErr: "mcptools: t: boom"},
		{name: "isError image only", res: &mcp.CallToolResult{Content: []mcp.Content{png}, IsError: true},
			limit: -1, wantErr: "mcptools: t: [image image/png, 2.0 KB]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mapResult("t", tc.res, tc.limit)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("mapResult: %v", err)
			}
			if got.Text != tc.wantText {
				t.Fatalf("Text = %q, want %q", got.Text, tc.wantText)
			}
			if (got.Structured != nil) != tc.wantStructured {
				t.Fatalf("Structured = %v, want set=%v", got.Structured, tc.wantStructured)
			}
			if tc.wantStructured && got.Structured != tc.res {
				t.Fatal("Structured is not the SDK result")
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	s := strings.Repeat("é", 100) // 200 bytes
	got := truncate(s, 51)
	body, _, _ := strings.Cut(got, "\n[truncated:")
	if len(body) != 50 || !utf8.ValidString(body) {
		t.Fatalf("body = %d bytes, valid=%v", len(body), utf8.ValidString(body))
	}
	if !strings.HasSuffix(got, "[truncated: 150 bytes omitted]") {
		t.Fatalf("marker = %q", got[len(body):])
	}
	if truncate(s, -1) != s || truncate(s, 200) != s {
		t.Fatal("truncate changed a string within its limit")
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KB", 3 << 20: "3.0 MB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}
