// Package textcut helps cut text at a byte limit.
package textcut

import "unicode/utf8"

// TrimPartialRune drops a UTF-8 sequence cut short at the end of b. Bytes
// that are not UTF-8 to begin with are left alone.
func TrimPartialRune(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}
