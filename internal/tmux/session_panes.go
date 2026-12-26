package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/agentstate"
)

// SessionPanes describes the panes that end when kwt closes a session.
type SessionPanes struct {
	// PIDs are the panes' own processes. A window that another session also
	// shows stays open, so its panes are left out. The PID of a dead pane can
	// belong to another process by now, so it is left out too.
	PIDs []int32
	// WorkingAgents names the agents that recorded that they are working.
	WorkingAgents []string
	// HoldsCaller reports that the calling process runs in the session.
	HoldsCaller bool
}

// ErrSessionAbsent reports that tmux has no such session, or no server.
var ErrSessionAbsent = errors.New("tmux session does not exist")

const sessionPaneFormat = "#{pid}\t#{session_id}\t#{pane_id}\t#{pane_pid}\t#{?#{window_linked},1,#{?#{session_grouped},1,#{pane_dead}}}\t#{" + agentstate.Option + "}"

// SessionPanes reads the panes of the session at endpoint.
func (s *WorkspaceSessions) SessionPanes(ctx context.Context, endpoint SessionEndpoint) (SessionPanes, error) {
	command, err := s.servers.commandForEndpoint(endpoint)
	if err != nil {
		return SessionPanes{}, err
	}
	output, stderr, err := command.runCommandOutputContextWithStderr(
		ctx, "list-panes", "-s", "-t", exactSessionTarget(endpoint.SessionName)+":", "-F", sessionPaneFormat,
	)
	if err != nil {
		if IsExplicitlyAbsentDiagnostic(stderr) {
			return SessionPanes{}, ErrSessionAbsent
		}
		return SessionPanes{}, fmt.Errorf("list tmux panes: %w, stderr: %s", err, strings.TrimSpace(stderr))
	}
	return parseSessionPanes(output, os.Getenv("TMUX"), os.Getenv("TMUX_PANE"))
}

func parseSessionPanes(output, callerTMUX, callerPane string) (SessionPanes, error) {
	var panes SessionPanes
	for line := range strings.Lines(output) {
		fields := strings.SplitN(strings.TrimRight(line, "\r\n"), "\t", 6)
		if len(fields) != 6 {
			return SessionPanes{}, fmt.Errorf("tmux returned a malformed pane: %q", line)
		}
		// TMUX is "<socket>,<server PID>,<session number>". A pane can move to
		// another session, so the number counts only in a popup, which has no
		// pane of its own.
		sameSession := callerPane == fields[2]
		if callerPane == "" {
			sameSession = strings.HasSuffix(callerTMUX, ","+strings.TrimPrefix(fields[1], "$"))
		}
		if sameSession && strings.Contains(callerTMUX, ","+fields[0]+",") {
			panes.HoldsCaller = true
		}
		if fields[4] == "1" {
			continue
		}
		pid, err := strconv.ParseInt(fields[3], 10, 32)
		if err != nil || pid <= 1 {
			return SessionPanes{}, fmt.Errorf("tmux returned a malformed pane process: %q", fields[3])
		}
		panes.PIDs = append(panes.PIDs, int32(pid))
		if state := strings.Fields(fields[5]); len(state) == 3 && state[0] == string(agentstate.Working) &&
			!slices.Contains(panes.WorkingAgents, state[2]) {
			panes.WorkingAgents = append(panes.WorkingAgents, state[2])
		}
	}
	return panes, nil
}
