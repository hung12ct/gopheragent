package agent

import "encoding/json"

// canonicalizeJSON returns a canonical form of s: unmarshal into any, then
// marshal back. encoding/json sorts map keys on marshal, so this yields the
// same output for inputs that differ only in key order or whitespace. Nested
// objects are canonicalized recursively by the stdlib.
//
// If s is not valid JSON, it is returned unchanged so the cache key stays
// stable even for malformed arguments.
//
// Numbers keep their exact digits: two IDs above 2^53 that differ in the last
// digit must not share a key, since a key match answers one call with the
// other's result.
func canonicalizeJSON(s string) string {
	v, ok := decodeJSONNumber(s)
	if !ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

// toolCacheKey derives the agent-loop cache key for a tool call. Using the
// canonical form of argsJSON means semantically identical calls hit the same
// cache entry regardless of how the LLM formatted its JSON.
func toolCacheKey(name, argsJSON string) string {
	return name + ":" + canonicalizeJSON(argsJSON)
}
