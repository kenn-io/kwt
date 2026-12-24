package tmux

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/agentstate"
)

// SessionPanes describes the panes that end when kwt closes a session.
type SessionPanes struct {
	// PIDs are the panes' own processes. A window that another session also
	// shows stays open, so its panes are left out.
	PIDs []int32
	// WorkingAgent names an agent that recorded that it is working.
	WorkingAgent string
	// HoldsCaller reports that the calling process runs in the session.
	HoldsCaller bool
}

const sessionPaneFormat = "#{pid}\t#{session_id}\t#{pane_id}\t#{pane_pid}\t#{window_linked}\t#{session_grouped}\t#{" + agentstate.Option + "}"

// SessionPanes reads the panes of the session at endpoint.
func (s *WorkspaceSessions) SessionPanes(ctx context.Context, endpoint SessionEndpoint) (SessionPanes, error) {
	command, err := s.servers.commandForEndpoint(endpoint)
	if err != nil {
		return SessionPanes{}, err
	}
	output, err := command.RunCommandOutputContext(
		ctx, "list-panes", "-s", "-t", exactSessionTarget(endpoint.SessionName)+":", "-F", sessionPaneFormat,
	)
	if err != nil {
		return SessionPanes{}, err
	}
	return parseSessionPanes(output, os.Getenv("TMUX"), os.Getenv("TMUX_PANE"))
}

func parseSessionPanes(output, callerTMUX, callerPane string) (SessionPanes, error) {
	var panes SessionPanes
	for line := range strings.Lines(output) {
		fields := strings.SplitN(strings.TrimRight(line, "\r\n"), "\t", 7)
		if len(fields) != 7 {
			return SessionPanes{}, fmt.Errorf("tmux returned a malformed pane: %q", line)
		}
		pid, err := strconv.ParseInt(fields[3], 10, 32)
		if err != nil {
			return SessionPanes{}, fmt.Errorf("tmux returned a malformed pane process: %w", err)
		}
		// TMUX is "<socket>,<server PID>,<session number>". A popup has no pane
		// of its own, and a pane can move to another session.
		sameServer := strings.Contains(callerTMUX, ","+fields[0]+",")
		if sameServer && (callerPane == fields[2] || strings.HasSuffix(callerTMUX, ","+strings.TrimPrefix(fields[1], "$"))) {
			panes.HoldsCaller = true
		}
		if fields[4] == "1" || fields[5] == "1" {
			continue
		}
		panes.PIDs = append(panes.PIDs, int32(pid))
		if state := strings.Fields(fields[6]); len(state) == 3 && state[0] == string(agentstate.Working) {
			panes.WorkingAgent = state[2]
		}
	}
	return panes, nil
}
