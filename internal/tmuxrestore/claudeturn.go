package tmuxrestore

import (
	"bytes"
	"encoding/json"
)

// claudeSyntheticModel is the model Claude Code records on a reply it wrote
// itself, such as an API error, rather than one a model sent.
const claudeSyntheticModel = "<synthetic>"

// ClaudeTurn reads a Claude Code transcript from its end for the model of
// the latest reply, and for whether the person stopped the latest turn.
// /model changes the model mid-conversation and also saves it as the default
// for new sessions, so neither the launch flags nor the person's settings say
// which model this conversation last used. A subagent's entries are not the
// conversation's. A transcript that cannot be read yields an empty Turn.
//
// Esc fires no hook, but Claude Code ends the turn in its transcript with an
// entry naming the reply it interrupted. Losing the tmux server or the machine
// writes none, so that entry as the conversation's last means the person
// stopped the turn.
func ClaudeTurn(path string) Turn {
	var turn Turn
	decided := false
	readBackward(path, func(line []byte) bool {
		if !decided {
			turn.Stopped, decided = parseClaudeEnd(line)
		}
		turn.Model = parseClaudeReply(line)
		return decided && turn.Model != ""
	})
	return turn
}

// parseClaudeEnd reports whether a transcript line can be the conversation's
// last entry, and if so whether it says the person stopped the turn. A line
// too long to read, which is nil, may be a newer prompt, so it counts as an
// entry that does not.
func parseClaudeEnd(line []byte) (stopped, entry bool) {
	if line == nil {
		return false, true
	}
	if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
		return false, false
	}
	var parsed struct {
		Type                 string `json:"type"`
		IsSidechain          bool   `json:"isSidechain"`
		InterruptedMessageID string `json:"interruptedMessageId"`
		Message              struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &parsed) != nil || parsed.IsSidechain ||
		(parsed.Type != "user" && parsed.Type != "assistant") {
		return false, false
	}
	return parsed.Type == "user" &&
		(parsed.InterruptedMessageID != "" || isClaudeInterruption(parsed.Message.Content)), true
}

// isClaudeInterruption reports whether a user entry's content is the notice
// Claude Code writes on Esc. It does not always name the reply it stopped, so
// the content itself counts: a single text block, which a typed prompt, saved
// as a string, never is.
func isClaudeInterruption(content json.RawMessage) bool {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil || len(blocks) != 1 || blocks[0].Type != "text" {
		return false
	}
	return blocks[0].Text == "[Request interrupted by user]" ||
		blocks[0].Text == "[Request interrupted by user for tool use]"
}

// parseClaudeReply returns the model of a transcript line that is a main
// conversation reply. Prompts and output can quote a reply, so only the
// entry's own type counts.
func parseClaudeReply(line []byte) string {
	if !bytes.Contains(line, []byte(`"assistant"`)) {
		return ""
	}
	var entry struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || entry.IsSidechain ||
		entry.Message.Model == claudeSyntheticModel {
		return ""
	}
	return entry.Message.Model
}
