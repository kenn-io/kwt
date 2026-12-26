package rex

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// A terminal data stream starts with a Ghostty snapshot, then carries the
// program's output. Rex adds its own messages in band as
// ESC _ rex1;<nonce>;<json> ESC \, using the nonce from the stream's
// WELCOME. The same sequence with another nonce was printed by a program
// and stays in the output.

type pieceKind int

const (
	pieceSnapshot pieceKind = iota
	pieceOutput
	pieceMessage
)

type piece struct {
	kind    pieceKind
	bytes   []byte
	message message
}

// message is one of Rex's in-band stream messages.
type message struct {
	Type     string `json:"type"`
	ExitCode *int   `json:"exit_code"`
}

// maxMessageBytes bounds a message whose end has not arrived. Real ones hold a
// few fields.
const maxMessageBytes = 1 << 20

var messageEnd = []byte("\x1b\\")

type streamFilter struct {
	marker     []byte
	pending    []byte
	inSnapshot bool
}

func newStreamFilter(nonce uint64) *streamFilter {
	return &streamFilter{marker: fmt.Appendf(nil, "\x1b_rex1;%d;", nonce), inSnapshot: true}
}

// push returns the pieces that the bytes read so far complete. It holds back
// a tail that could begin a Rex message.
func (f *streamFilter) push(data []byte) ([]piece, error) {
	buffer := append(f.pending, data...) //nolint:gocritic // pending is replaced below.
	var pieces []piece
	for {
		at := bytes.Index(buffer, f.marker)
		if at < 0 {
			ready := len(buffer) - partialTail(buffer, f.marker)
			pieces = f.emit(pieces, buffer[:ready])
			f.pending = bytes.Clone(buffer[ready:])
			return pieces, nil
		}
		pieces = f.emit(pieces, buffer[:at])
		body := buffer[at+len(f.marker):]
		length := bytes.Index(body, messageEnd)
		if length < 0 {
			if len(body) > maxMessageBytes {
				return nil, fmt.Errorf("a Rex message is longer than %d bytes", maxMessageBytes)
			}
			f.pending = bytes.Clone(buffer[at:])
			return pieces, nil
		}
		var m message
		// An unreadable message still ends the snapshot.
		_ = json.Unmarshal(body[:length], &m)
		f.inSnapshot = false
		pieces = append(pieces, piece{kind: pieceMessage, message: m})
		buffer = body[length+len(messageEnd):]
	}
}

func (f *streamFilter) emit(pieces []piece, data []byte) []piece {
	if len(data) == 0 {
		return pieces
	}
	kind := pieceOutput
	if f.inSnapshot {
		kind = pieceSnapshot
	}
	return append(pieces, piece{kind: kind, bytes: append([]byte(nil), data...)})
}

// partialTail reports how many bytes at the end of data begin marker.
func partialTail(data, marker []byte) int {
	for n := min(len(marker)-1, len(data)); n > 0; n-- {
		if bytes.HasSuffix(data, marker[:n]) {
			return n
		}
	}
	return 0
}
