package agentstate

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
)

// RexRecordID is the child Program Status record ID owned by kwt inside Rex
// panes. Clearing it never touches the pane's root record or other child IDs.
const RexRecordID = "kwt"

var (
	validRexBlockID = regexp.MustCompile(`^block:[0-9A-Za-z-]+$`)
	validRexAppName = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,32}$`)
)

// MultiRecorder fans out Record and Clear to every non-nil recorder.
type MultiRecorder []Recorder

func (m MultiRecorder) Record(ctx context.Context, value string) error {
	var errs []error
	for _, r := range m {
		if r == nil {
			continue
		}
		if err := r.Record(ctx, value); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m MultiRecorder) Clear(ctx context.Context) error {
	var errs []error
	for _, r := range m {
		if r == nil {
			continue
		}
		if err := r.Clear(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// FormatRexOSC7501 encodes an agent hook state as an OSC 7501 Program Status
// escape sequence under kwt's child record ID. Returns empty string for an
// unrecognized state.
func FormatRexOSC7501(state State, agent string) string {
	var body string
	switch state {
	case Working:
		body = "id=" + RexRecordID + ":state=working"
	case Approval:
		body = "id=" + RexRecordID + ":state=blocked:kind=permission"
	case Input:
		body = "id=" + RexRecordID + ":state=blocked:kind=question"
	case Done:
		body = "id=" + RexRecordID + ":state=done"
	default:
		return ""
	}
	if app := strings.TrimSpace(agent); validRexAppName.MatchString(app) {
		body += ":app=" + app
	}
	return "\x1b]7501;" + body + "\x1b\\"
}

// FormatRexClearOSC7501 encodes an OSC 7501 clear sequence scoped strictly to
// kwt's child record ID.
func FormatRexClearOSC7501() string {
	return "\x1b]7501;id=" + RexRecordID + ":state=clear\x1b\\"
}

// RexRecorder writes OSC 7501 Program Status records to the current Rex pane's
// controlling terminal when running directly inside Rex (not nested in tmux).
type RexRecorder struct {
	blockID       string
	termProgram   string
	tmux          string
	writeSequence func(ctx context.Context, seq string) error
}

// NewRexRecorder reads the calling process's Rex and tmux environment.
func NewRexRecorder() RexRecorder {
	return RexRecorder{
		blockID:       strings.TrimSpace(os.Getenv("REX_BLOCK")),
		termProgram:   strings.TrimSpace(os.Getenv("TERM_PROGRAM")),
		tmux:          strings.TrimSpace(os.Getenv("TMUX")),
		writeSequence: writeRexPaneTTY,
	}
}

func (r RexRecorder) active() bool {
	return r.tmux == "" && r.termProgram == "rex" && validRexBlockID.MatchString(r.blockID)
}

func (r RexRecorder) Record(ctx context.Context, value string) error {
	if !r.active() {
		return nil
	}
	fields := strings.Fields(value)
	if len(fields) < 3 {
		return nil
	}
	seq := FormatRexOSC7501(State(fields[0]), fields[2])
	if seq == "" {
		return nil
	}
	return r.write(ctx, seq)
}

func (r RexRecorder) Clear(ctx context.Context) error {
	if !r.active() {
		return nil
	}
	return r.write(ctx, FormatRexClearOSC7501())
}

func (r RexRecorder) write(ctx context.Context, seq string) error {
	fn := r.writeSequence
	if fn == nil {
		fn = writeRexPaneTTY
	}
	return fn(ctx, seq)
}
