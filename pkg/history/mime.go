package history

import (
	"net/http"
	"strings"
)

// SniffImageMIME returns the image MIME type that data's leading bytes
// identify (PNG, JPEG, GIF, WebP, BMP, ICO), or "image/png" when they match
// no image signature. Adapters call it for an image part whose MIME is
// empty: providers reject an image whose declared type does not match its
// bytes, so guessing PNG for a JPEG fails the whole request.
func SniffImageMIME(data []byte) string {
	// DetectContentType reads at most the first 512 bytes.
	if mime := http.DetectContentType(data); strings.HasPrefix(mime, "image/") {
		return mime
	}
	return "image/png"
}
