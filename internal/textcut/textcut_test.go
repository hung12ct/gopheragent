package textcut

import "testing"

func TestTrimPartialRune(t *testing.T) {
	for in, want := range map[string]string{
		"":           "",
		"abc":        "abc",
		"aế":         "aế",
		"aế"[:3]:     "a",
		"aế"[:2]:     "a",
		"😀"[:3]:      "",
		"a\xff":      "a\xff",
		"\x80\x80":   "\x80\x80",
		"a\x80\x80b": "a\x80\x80b",
	} {
		if got := string(TrimPartialRune([]byte(in))); got != want {
			t.Errorf("TrimPartialRune(%q) = %q, want %q", in, got, want)
		}
	}
}
