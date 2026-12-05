package agent

import (
	"encoding/json"
	"sync"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// imagePartTokens is the flat estimate for one image part: about what
// Anthropic bills for a full-size image. Sizes are not read, so the
// estimate stays free of decoding.
const imagePartTokens = 1600

// imageDroppedNote replaces an image the emergency prune left out.
const imageDroppedNote = "[System: image omitted to fit the token budget]"

// estimatePartTokens estimates multimodal parts: text by length like
// Content, a flat imagePartTokens per image.
func estimatePartTokens(parts []history.MediaPart) int {
	total := 0
	for _, p := range parts {
		if p.Type == history.PartImage {
			total += imagePartTokens
			continue
		}
		total += len(p.Text) / 4
	}
	return total
}

// toolSchemaCache memoizes the estimated size of a registry's tool
// definitions, which ride on every request. Keyed by registry identity
// and size: Register is the only way a registry's definitions change, so
// the steady state is one mutex round trip and no allocation per call.
type toolSchemaCache struct {
	mu   sync.Mutex
	reg  *tools.Registry
	n    int
	toks int
}

// tokens returns the estimate for reg, computing it outside the lock when
// the cached entry is for another registry or size.
func (c *toolSchemaCache) tokens(reg *tools.Registry) int {
	if reg == nil {
		return 0
	}
	n := reg.Len()
	c.mu.Lock()
	if c.reg == reg && c.n == n {
		toks := c.toks
		c.mu.Unlock()
		return toks
	}
	c.mu.Unlock()
	toks := estimateToolTokens(reg)
	c.mu.Lock()
	c.reg, c.n, c.toks = reg, n, toks
	c.mu.Unlock()
	return toks
}

// estimateToolTokens sizes every tool's name, description and parameter
// schema at the 4-bytes-per-token heuristic.
func estimateToolTokens(reg *tools.Registry) int {
	total := 0
	for _, t := range reg.All() {
		d := t.Descriptor()
		size := len(d.Name) + len(d.Description)
		if len(d.Parameters.Raw) > 0 {
			size += len(d.Parameters.Raw)
		} else if b, err := json.Marshal(d.Parameters); err == nil {
			size += len(b)
		}
		total += size / 4
	}
	return total
}

// dropOldImages replaces the image parts of every message before
// protectStart with a text note, the last resort for a request still over
// the budget after the emergency prune. It rewrites msgs in place, so msgs
// must be a slice the caller owns; each rewritten message gets a fresh
// Parts slice, so stored history is never touched. Part counts are kept,
// which keeps the request invariant's comparison meaningful.
func dropOldImages(msgs []history.Message, protectStart int) []ContextRef {
	var changes []ContextRef
	for i := range min(protectStart, len(msgs)) {
		m := &msgs[i]
		if !hasImagePart(m.Parts) {
			continue
		}
		estBefore := estimatePartTokens(m.Parts)
		parts := make([]history.MediaPart, len(m.Parts))
		for k, p := range m.Parts {
			if p.Type == history.PartImage {
				p = history.NewTextPart(imageDroppedNote)
			}
			parts[k] = p
		}
		m.Parts = parts
		changes = append(changes, contextRefFor(i, *m, ContextChangeImagesDropped, estBefore, estimatePartTokens(parts)))
	}
	return changes
}

func hasImagePart(parts []history.MediaPart) bool {
	for _, p := range parts {
		if p.Type == history.PartImage {
			return true
		}
	}
	return false
}
