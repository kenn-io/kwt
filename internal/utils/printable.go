package utils

import (
	"fmt"
	"strings"
	"unicode"
)

// Printable returns a name for the terminal with its invisible characters
// written as escapes. Git, tmux, and file systems accept names that hold
// control characters or characters that reorder text. Printed as they are, they
// can move the cursor, run a terminal command, or make a name look like another.
func Printable(name string) string { return escapeInvisible(name, false) }

// PrintableText is Printable for a message, which keeps its lines and tabs.
func PrintableText(text string) string { return escapeInvisible(text, true) }

func escapeInvisible(text string, keepLayout bool) string {
	hidden := func(r rune) bool {
		if keepLayout && (r == '\n' || r == '\t') {
			return false
		}
		// The joiners shape letters in some scripts and combine emoji.
		return r != '\u200c' && r != '\u200d' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	}
	valid := strings.ToValidUTF8(text, "\uFFFD")
	if strings.IndexFunc(valid, hidden) < 0 {
		return valid
	}
	var b strings.Builder
	for _, r := range valid {
		switch {
		case !hidden(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	return b.String()
}
