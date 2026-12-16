// Package modelslug validates the unhashed model slug carried by the outbound
// telemetry payloads (epic 35.17 AC6), and holds the one list of tokens that
// mark a model as pre-release. It is a stdlib-only leaf so internal/scorecard,
// internal/telemetry, internal/personas and internal/quickstart can share them
// without depending on each other.
package modelslug

import "strings"

// MaxLen is the longest model slug sent on the wire, in bytes.
const MaxLen = 128

// Sanitize returns model unchanged when it is a plain catalog slug, and the empty
// string otherwise. A plain slug is at most MaxLen bytes, each one of
// [A-Za-z0-9._:/~@+-]; so a slug containing a control character, whitespace, or any
// other byte (including any non-ASCII byte) is sent as an empty model. The model is
// the one payload field that is not hashed, so it must never carry free text.
func Sanitize(model string) string {
	if len(model) > MaxLen {
		return ""
	}
	for i := 0; i < len(model); i++ {
		if !allowed(model[i]) {
			return ""
		}
	}
	return model
}

func allowed(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	switch c {
	case '.', '_', ':', '/', '~', '@', '+', '-':
		return true
	}
	return false
}

// previewTokens mark a model as preview/pre-release. Derived from the persona
// catalog's Phase 1 spike (`-preview`, `-exp` observed live; the rest retained
// as forward-looking watch tokens). Callers match them as whole tokens, never
// bare substrings, so stable models are not over-excluded on collisions (e.g.
// "latest" contains "test", "search" contains "rc").
var previewTokens = map[string]bool{
	"preview": true, "beta": true, "exp": true, "alpha": true,
	"rc": true, "experimental": true, "nightly": true, "snapshot": true,
}

// IsPreviewToken reports whether one whole token (a slug segment or a word)
// marks a model as preview/pre-release. Case is ignored.
func IsPreviewToken(tok string) bool {
	return previewTokens[strings.ToLower(tok)]
}
