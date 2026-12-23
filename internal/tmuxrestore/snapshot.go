package tmuxrestore

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/agentstate"
	kwttmux "go.kenn.io/kwt/internal/tmux"
)

// Pane is one saved pane, keyed by its index in the window. tmux assigns
// layout cells by pane index, so the index is what ties a saved pane to its
// place in the layout.
type Pane struct {
	Index  int    `json:"index"`
	ID     string `json:"id"`
	Left   int    `json:"left"`
	Top    int    `json:"top"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Active bool   `json:"active,omitempty"`
	Dir    string `json:"dir"`
	// Generation names the kwt checkout that held Dir, for a pane with an
	// agent. A restore uses it to notice another checkout at the same path.
	Generation  string  `json:"generation,omitempty"`
	Resume      *Record `json:"resume,omitempty"`
	PresetAgent string  `json:"preset_agent,omitempty"`
	// Activity is the state the pane's agent hook last recorded, so a
	// restore can tell a turn the server's loss cut short.
	Activity *Activity `json:"activity,omitempty"`
	// PID and Command are the pane's first process and the program in its
	// foreground. A save uses them to find an agent that has no record, and
	// they mean nothing once the server is gone.
	PID     int32  `json:"-"`
	Command string `json:"-"`
	// Closed marks the conversation last ended on purpose in this pane; see
	// closedMarker.
	Closed string `json:"-"`
	// Dead is set once the pane's command ended and tmux kept the pane.
	Dead bool `json:"-"`
}

// Activity is an agent's lifecycle state as its hook recorded it in the
// pane: working, approval, input, or done.
type Activity struct {
	State string `json:"state"`
	Agent string `json:"agent"`
}

// parseActivity reads the "<state> <unix-seconds> <agent>" value hooks
// write; anything else is no activity.
func parseActivity(value string) *Activity {
	f := strings.Fields(value)
	if len(f) != 3 {
		return nil
	}
	return &Activity{State: f[0], Agent: f[2]}
}

// endedOnPurpose reports whether rec is the conversation last ended on
// purpose in the pane, in the process that ended it.
func (p Pane) endedOnPurpose(rec *Record) bool {
	return p.Closed != "" &&
		(p.Closed == rec.ConversationID || p.Closed == closedMarker(rec.ConversationID, rec.Process))
}

// Window is one saved window. A window linked into several sessions is saved
// once and referenced from each.
type Window struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	AutoRename bool   `json:"auto_rename,omitempty"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Layout     string `json:"layout"`
	Zoomed     bool   `json:"zoomed,omitempty"`
	Panes      []Pane `json:"panes"`
}

// WindowRef places a window in a session.
type WindowRef struct {
	Key    string `json:"key"`
	Index  int    `json:"index"`
	Active bool   `json:"active,omitempty"`
}

// Session is one saved session.
type Session struct {
	ID                  string      `json:"id"`
	Name                string      `json:"name"`
	Created             string      `json:"created"`
	Path                string      `json:"path"`
	WorkspaceIdentity   string      `json:"workspace_identity,omitempty"`
	WorkspaceGeneration string      `json:"workspace_generation,omitempty"`
	Windows             []WindowRef `json:"windows"`
}

// Snapshot is the state of one tmux server.
type Snapshot struct {
	Socket   Socket            `json:"socket"`
	Server   ServerID          `json:"server"`
	SavedAt  int64             `json:"saved_at"`
	Sessions []Session         `json:"sessions"`
	Windows  map[string]Window `json:"windows"`
	// Gone maps a pane ID and conversation ID to when a save first found
	// that conversation's agent process gone.
	Gone map[string]int64 `json:"gone,omitempty"`
}

// paneFields lists the list-panes format fields in order, after the server ID.
var paneFields = []string{
	"#{session_id}", "#{session_name}", "#{session_created}", "#{session_path}",
	"#{@kwt-workspace-id}", "#{@kwt-workspace-generation}",
	"#{window_id}", "#{window_index}", "#{window_name}", "#{automatic-rename}",
	"#{window_width}", "#{window_height}", "#{window_layout}",
	"#{window_active}", "#{window_zoomed_flag}",
	"#{pane_index}", "#{pane_left}", "#{pane_top}", "#{pane_width}", "#{pane_height}",
	// A pane whose command has ended has no current path, only a start path.
	"#{pane_active}", "#{?pane_current_path,#{pane_current_path},#{pane_start_path}}", "#{pane_id}",
	"#{pane_pid}", "#{pane_current_command}", "#{" + ClosedOption + "}",
	"#{" + kwttmux.PaneAgentOption + "}", "#{" + agentstate.Option + "}",
	"#{pane_dead}", "#{" + ResumeOption + "}",
}

// ReadSnapshot reads every session on the server. The server ID is read in
// the same call as the panes so the snapshot cannot mix two servers.
func ReadSnapshot(ctx context.Context, t Tmux) (Snapshot, error) {
	// list-panes -a fails on a server with no sessions, which exit-empty off
	// keeps running; such a server's snapshot is empty.
	output, err := t.Run(ctx, "display-message", "-p", "#{pid}\t#{start_time}\t#{server_sessions}")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read tmux server: %w", err)
	}
	if f := strings.Split(strings.TrimSpace(output), "\t"); len(f) == 3 && f[2] == "0" {
		snap, err := parsePanes(ServerID{PID: f[0], StartTime: f[1]}, nil)
		snap.Socket = t.Socket
		return snap, err
	}
	// Directory and window names can hold any character. A separator that
	// nobody can guess keeps a name from posing as other fields or panes.
	mark := rand.Text()
	separator, end := "kwt"+mark+"f", "kwt"+mark+"e"
	output, err = t.Run(ctx, "list-panes", "-a", "-F",
		"#{pid}"+separator+"#{start_time}"+separator+strings.Join(paneFields, separator)+end)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read tmux panes: %w", err)
	}
	var server ServerID
	var panes [][]string
	for record := range strings.SplitSeq(output, end) {
		record = strings.TrimPrefix(record, "\n")
		if record == "" {
			continue
		}
		fields := strings.Split(record, separator)
		if len(fields) != len(paneFields)+2 {
			return Snapshot{}, fmt.Errorf("unexpected tmux pane with %d fields", len(fields))
		}
		server = ServerID{PID: fields[0], StartTime: fields[1]}
		panes = append(panes, fields[2:])
	}
	snap, err := parsePanes(server, panes)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Socket = t.Socket
	return snap, nil
}

func parsePanes(server ServerID, panes [][]string) (Snapshot, error) {
	snap := Snapshot{Server: server, Windows: map[string]Window{}}
	sessionIndex := map[string]int{}
	seenRef := map[string]bool{}
	seenPane := map[string]bool{}
	for _, f := range panes {
		if len(f) != len(paneFields) {
			return Snapshot{}, fmt.Errorf("unexpected tmux pane with %d fields", len(f))
		}
		ints, err := atois(f[7], f[10], f[11], f[15], f[16], f[17], f[18], f[19])
		if err != nil {
			return Snapshot{}, err
		}
		windowIndex, width, height := ints[0], ints[1], ints[2]
		// A new server can reuse both a PID and window IDs, so the key names
		// the whole server.
		key := server.PID + ":" + server.StartTime + ":" + f[6]

		i, ok := sessionIndex[f[0]]
		if !ok {
			i = len(snap.Sessions)
			sessionIndex[f[0]] = i
			snap.Sessions = append(snap.Sessions, Session{
				ID: f[0], Name: f[1], Created: f[2], Path: f[3],
				WorkspaceIdentity: f[4], WorkspaceGeneration: f[5],
			})
		}
		refKey := f[0] + "\x00" + key
		if !seenRef[refKey] {
			seenRef[refKey] = true
			snap.Sessions[i].Windows = append(snap.Sessions[i].Windows, WindowRef{
				Key: key, Index: windowIndex, Active: f[13] == "1",
			})
		}

		window, ok := snap.Windows[key]
		if !ok {
			window = Window{
				Key: key, Name: f[8], AutoRename: f[9] == "1",
				Width: width, Height: height, Layout: f[12], Zoomed: f[14] == "1",
			}
		}
		paneKey := key + "\x00" + f[15]
		if !seenPane[paneKey] {
			seenPane[paneKey] = true
			pane := Pane{
				Index: ints[3], Left: ints[4], Top: ints[5], Width: ints[6], Height: ints[7],
				Active: f[20] == "1", Dir: f[21], ID: f[22], Command: f[24], Closed: f[25], PresetAgent: f[26],
				Activity: parseActivity(f[27]), Dead: f[28] == "1",
			}
			if pid, err := strconv.ParseInt(f[23], 10, 32); err == nil {
				pane.PID = int32(pid)
			}
			if f[29] != "" {
				if record, err := DecodeRecord(f[29]); err == nil {
					pane.Resume = record
				}
			}
			window.Panes = append(window.Panes, pane)
		}
		snap.Windows[key] = window
	}
	for key, window := range snap.Windows {
		slices.SortFunc(window.Panes, func(a, b Pane) int { return cmp.Compare(a.Index, b.Index) })
		snap.Windows[key] = window
	}
	for i := range snap.Sessions {
		slices.SortFunc(snap.Sessions[i].Windows, func(a, b WindowRef) int { return cmp.Compare(a.Index, b.Index) })
	}
	return snap, nil
}

func atois(values ...string) ([]int, error) {
	out := make([]int, len(values))
	for i, value := range values {
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("unexpected tmux number %q: %w", value, err)
		}
		out[i] = n
	}
	return out, nil
}
