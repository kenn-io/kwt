package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPrintable(t *testing.T) {
	for _, tt := range []struct{ in, name, text string }{
		{"feature/añadir-日本-👩‍💻", "feature/añadir-日本-👩‍💻", "feature/añadir-日本-👩‍💻"},
		{"a\x1b]0;title\x07b", `a\x1b]0;title\x07b`, `a\x1b]0;title\x07b`},
		{"c1\u009b2J", `c1\x9b2J`, `c1\x9b2J`},
		{"raw\x9b2J", "raw\uFFFD2J", "raw\uFFFD2J"},
		{"safe\u202egnp.exe", `safe\u202egnp.exe`, `safe\u202egnp.exe`},
		{"one\r\n\ttwo", `one\x0d\x0a\x09two`, "one\\x0d\n\ttwo"},
	} {
		assert.Equal(t, tt.name, Printable(tt.in))
		assert.Equal(t, tt.text, PrintableText(tt.in))
	}
}

func TestPrintableFrameKeepsOnlyStyles(t *testing.T) {
	in := "\x1b[1;38;5;10mok\x1b[0m\n\x1b[2Jcleared \x1b]0;title\x07 \u202egnp \x1b"
	assert.Equal(t, "\x1b[1;38;5;10mok\x1b[0m\n"+`\x1b[2Jcleared \x1b]0;title\x07 \u202egnp \x1b`, PrintableFrame(in))
}
