package tmuxrestore

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
)

// Turn is what an agent's conversation log says about its latest turn: the
// model and reasoning effort it used, which the person can change
// mid-conversation, and how it ended: for Codex, whether it was still running
// when the log stops, and for Claude Code, whether the person stopped it.
type Turn struct {
	Model  string
	Effort string
	// Sandbox and Approval are a Codex turn's policy, as the values its -s
	// and -a flags take. Approval can also be "untrusted", which Codex uses in
	// an untrusted folder. Each is empty when the log does not say.
	Sandbox  string
	Approval string
	// Reviewer names who answers Codex's approval requests: "user", or Codex's
	// automatic review. It is empty when the log does not say.
	Reviewer string
	// Unfinished means the turn started but never completed or was
	// aborted, as when the machine restarts while Codex works.
	Unfinished bool
	// Stopped means the person ended the turn with Esc, for Claude Code,
	// whose hooks do not report it.
	Stopped bool
}

const (
	// rolloutChunk is how much of a log readBackward reads at a time.
	rolloutChunk = 1 << 20
	// turnLineLimit bounds a line readBackward will read. A turn context or
	// reply header is a few KB; longer lines hold output, and are passed as
	// nil instead.
	turnLineLimit = 1 << 20
)

// turnMarkers are the rollout entries CodexTurn reads. Codex writes
// task_started and a turn context when a turn begins, and task_complete or
// turn_aborted when it ends.
var turnMarkers = [][]byte{
	[]byte(`"turn_context"`), []byte(`"task_started"`), []byte(`"task_complete"`), []byte(`"turn_aborted"`),
}

// CodexTurn reads a Codex rollout from its end for the latest turn. The
// last turn context holds the settings the person was using, and the turn
// is unfinished when no completion follows its start. Rollouts grow to
// gigabytes, so it stops once it knows both. A compressed or unreadable
// rollout yields an empty Turn.
func CodexTurn(path string) Turn {
	var turn Turn
	decided := false
	// read applies one line and reports whether the turn is known.
	read := func(line []byte) bool {
		kind, settings := parseTurnLine(line)
		switch kind {
		case "turn_context":
			if !decided {
				turn.Unfinished, decided = true, true
			}
			settings.Unfinished = turn.Unfinished
			turn = settings
		case "task_started":
			if !decided {
				turn.Unfinished, decided = true, true
			}
		case "task_complete", "turn_aborted":
			decided = true
		}
		return decided && turn.Model != ""
	}
	if !readBackward(path, read) {
		return Turn{}
	}
	return turn
}

// readBackward calls visit with each line of the JSON Lines file at path,
// last line first, until visit returns true. Agent logs grow to gigabytes,
// so it reads the file in chunks from the end, and passes a line longer than
// turnLineLimit as nil, unread. It reports false when the file could not be read; a
// compressed log is not read at all.
func readBackward(path string, visit func(line []byte) bool) bool {
	if !strings.HasSuffix(path, ".jsonl") {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	// partial holds the start of the line that ends where the bytes read so
	// far begin; its own start is still before pos.
	var partial []byte
	overlong := false
	for pos := info.Size(); pos > 0; {
		n := min(int64(rolloutChunk), pos)
		pos -= n
		data := make([]byte, n, int(n)+len(partial))
		if _, err := f.ReadAt(data, pos); err != nil && err != io.EOF {
			return false
		}
		data = append(data, partial...)
		end := len(data)
		for {
			nl := bytes.LastIndexByte(data[:end], '\n')
			if nl < 0 {
				break
			}
			line := data[nl+1 : end]
			if overlong {
				line = nil
			}
			if visit(line) {
				return true
			}
			overlong = false
			end = nl
		}
		partial = data[:end]
		if len(partial) > turnLineLimit {
			partial, overlong = nil, true
		}
	}
	if !overlong {
		visit(partial)
	}
	return true
}

// parseTurnLine returns which turn marker a rollout line is, if any, with a
// turn context's settings. Output can quote a marker, so only the entry's own
// type counts.
func parseTurnLine(line []byte) (string, Turn) {
	if !slices.ContainsFunc(turnMarkers, func(m []byte) bool { return bytes.Contains(line, m) }) {
		return "", Turn{}
	}
	var entry struct {
		Type    string `json:"type"`
		Payload struct {
			Type     string          `json:"type"`
			Model    string          `json:"model"`
			Effort   string          `json:"effort"`
			Approval json.RawMessage `json:"approval_policy"`
			Sandbox  json.RawMessage `json:"sandbox_policy"`
			Reviewer string          `json:"approvals_reviewer"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return "", Turn{}
	}
	switch {
	case entry.Type == "turn_context" && entry.Payload.Model != "":
		turn := Turn{Model: entry.Payload.Model, Effort: entry.Payload.Effort, Reviewer: entry.Payload.Reviewer}
		if len(entry.Payload.Approval) > 0 {
			// Codex can also decide per kind of action, and older versions had
			// more values. No flag takes those, so the value that still asks
			// takes their place.
			turn.Approval = "on-request"
			var approval string
			if json.Unmarshal(entry.Payload.Approval, &approval) == nil && (approval == "never" || approval == "untrusted") {
				turn.Approval = approval
			}
			if approval == "" {
				// The rules can deny requests that an automatic review would grant.
				turn.Reviewer = "user"
			}
		}
		var sandbox struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(entry.Payload.Sandbox, &sandbox) == nil &&
			slices.Contains([]string{"read-only", "workspace-write", "danger-full-access"}, sandbox.Type) {
			turn.Sandbox = sandbox.Type
		}
		return "turn_context", turn
	case entry.Type == "event_msg":
		switch entry.Payload.Type {
		case "task_started", "task_complete", "turn_aborted":
			return entry.Payload.Type, Turn{}
		}
	}
	return "", Turn{}
}
