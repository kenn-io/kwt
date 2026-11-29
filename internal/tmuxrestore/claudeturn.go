package tmuxrestore

import (
	"bytes"
	"encoding/json"
)

// claudeSyntheticModel is the model Claude Code records on a reply it wrote
// itself, such as an API error, rather than one a model sent.
const claudeSyntheticModel = "<synthetic>"

// ClaudeTurn reads a Claude Code transcript from its end for the model of
// the latest reply. /model changes the model mid-conversation and also saves
// it as the default for new sessions, so neither the launch flags nor the
// person's settings say which model this conversation last used. A
// subagent's reply is not the conversation's model. A transcript with no
// reply, or one that cannot be read, yields an empty Turn.
func ClaudeTurn(path string) Turn {
	var turn Turn
	readBackward(path, func(line []byte) bool {
		turn.Model = parseClaudeReply(line)
		return turn.Model != ""
	})
	return turn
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
