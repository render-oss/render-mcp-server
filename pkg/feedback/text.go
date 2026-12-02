package feedback

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// cleanLine cleans agent- or client-supplied text that must stay on one line:
// line breaks and runs of whitespace become single spaces, so the text cannot
// forge extra lines in Slack.
func cleanLine(s string, maxRunes int) string {
	return truncate(strings.Join(strings.Fields(stripUnsafe(capBytes(s, maxRunes), false)), " "), maxRunes)
}

// cleanText is cleanLine for multi-line text: it keeps line breaks.
func cleanText(s string, maxRunes int) string {
	return truncate(strings.TrimSpace(stripUnsafe(capBytes(s, maxRunes), true)), maxRunes)
}

// stripUnsafe removes control characters and Unicode bidi controls, which can
// hide or reorder text (for example, to disguise a link). Tabs become spaces;
// line and paragraph separators become line breaks or spaces.
func stripUnsafe(s string, keepNewlines bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\u2028' || r == '\u2029':
			if keepNewlines {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		case r == '\t':
			b.WriteByte(' ')
		case r == utf8.RuneError, unicode.Is(unicode.Cc, r), unicode.Is(unicode.Bidi_Control, r):
			// Drop invalid UTF-8, other control characters (including \r),
			// and bidi controls.
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// capBytes cuts s to the most bytes maxRunes runes can take, before any
// per-rune work. The schema advertises maxLength, but mcp-go does not enforce
// it, so input can be as large as the request body.
func capBytes(s string, maxRunes int) string {
	if limit := maxRunes * utf8.UTFMax; len(s) > limit {
		return s[:limit]
	}
	return s
}

func truncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(capBytes(s, maxRunes))
	return string(runes[:maxRunes-1]) + "…"
}
