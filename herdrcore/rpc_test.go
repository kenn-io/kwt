package herdrcore

import (
	"bufio"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMutationReplyBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, method, reply                string
		cancel, uncertain, result, success bool
	}{
		{"before dispatch", "terminal.label", "", true, false, false, false},
		{"read failure", "terminal.get", "", false, false, false, false},
		{"mismatched refusal", "terminal.label", `{"id":2,"error":{"message":"no"}}`, false, true, false, false},
		{"missing result", "terminal.kill", `{"id":1}`, false, true, false, false},
		{"list missing result", "terminal.list", `{"id":1}`, false, false, true, false},
		{"get missing result", "terminal.get", `{"id":1}`, false, false, true, false},
		{"subscription missing result", "events.subscribe", `{"id":1}`, false, false, false, true},
		{"malformed reply", "terminal.rm", `{`, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			var sent strings.Builder
			s := &Client{scanner: bufio.NewScanner(strings.NewReader(tc.reply)), writer: &sent, closer: func() error { return nil }}
			var result any
			var target any
			if tc.result {
				target = &result
			}
			err := s.call(ctx, tc.method, nil, target)
			if (err == nil) != tc.success || errors.Is(err, ErrOutcomeUncertain) != tc.uncertain {
				t.Fatalf("call error: %v, want uncertain=%v", err, tc.uncertain)
			}
			if tc.cancel && (!errors.Is(err, context.Canceled) || sent.Len() != 0) {
				t.Fatalf("canceled call: %q, %v", sent.String(), err)
			}
		})
	}
}
