package rex

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ProgramStatus is one OSC 7501 Program Status record reported by a program
// running in a Rex terminal block.
type ProgramStatus struct {
	State        string `json:"state"`
	Kind         string `json:"kind,omitempty"`
	App          string `json:"app,omitempty"`
	EffectiveApp string `json:"effective_app,omitempty"`
	Title        string `json:"title,omitempty"`
	Msg          string `json:"msg,omitempty"`
	UpdatedAt    string `json:"updated_at"`
}

// SessionWindow summarizes one window in a Rex session.
type SessionWindow struct {
	WindowID       string `json:"window_id"`
	Label          string `json:"label"`
	Index          int    `json:"index"`
	FocusedBlockID string `json:"focused_block_id,omitempty"`
}

// Session summarizes one Rex session, including sessions with no windows.
type Session struct {
	SessionID      string          `json:"session_id"`
	Label          string          `json:"label"`
	ActiveWindowID string          `json:"active_window_id,omitempty"`
	Windows        []SessionWindow `json:"windows"`
}

// Inventory is the sessions and terminals on a Rex server.
type Inventory struct {
	Sessions  []Session  `json:"sessions"`
	Terminals []Terminal `json:"terminals"`
}

// Terminal is one terminal block in a Rex session window.
type Terminal struct {
	SessionID    string `json:"session_id"`
	SessionLabel string `json:"session_label"`
	WindowID     string `json:"window_id"`
	WindowLabel  string `json:"window_label"`
	// WindowIndex is the window's 1-based position in its session.
	WindowIndex int    `json:"window_index"`
	BlockID     string `json:"block_id"`
	Label       string `json:"label"`
	// Title is the title the program running in the terminal last set.
	Title string `json:"title,omitempty"`
	// Program is the name of the terminal's foreground process.
	Program string `json:"program,omitempty"`
	// Cwd is the foreground process's working directory.
	Cwd string `json:"cwd,omitempty"`
	// Name is what Rex shows for the terminal: its title, or else its
	// program and directory, with the account's home shown as ~.
	Name string `json:"name"`
	// Focused marks the block that has focus in its window.
	Focused bool `json:"focused,omitempty"`
	// Statuses maps each Program Status record ID ("" for the root record) to
	// its current record. Non-nil empty map means the server supports
	// program_status and reported zero records; nil means unavailable.
	Statuses *map[string]ProgramStatus `json:"statuses,omitempty"`
}

type sessionView struct {
	SessionID      string `json:"session_id"`
	Label          string `json:"label"`
	ActiveWindowID string `json:"active_window_id"`
	Windows        []struct {
		WindowID       string `json:"window_id"`
		Label          string `json:"label"`
		FocusedBlockID string `json:"focused_block_id"`
		Layers         []struct {
			Blocks []struct {
				BlockID     string `json:"block_id"`
				CreatorName string `json:"creator_name"`
				Label       string `json:"label"`
			} `json:"blocks"`
		} `json:"layers"`
	} `json:"windows"`
}

// Inventory lists every session (including windowless sessions) and every
// terminal block placed in their windows, enriched with Program Status records
// when supported by the server. A session that ends while it is being listed
// is left out.
func (c *Client) Inventory(ctx context.Context) (Inventory, error) {
	return c.inventory(ctx, true)
}

// Terminals lists the terminal blocks placed in every session's windows.
// A session that ends while it is being listed is left out.
func (c *Client) Terminals(ctx context.Context) ([]Terminal, error) {
	inv, err := c.inventory(ctx, true)
	if err != nil {
		return nil, err
	}
	return inv.Terminals, nil
}

func (c *Client) inventory(ctx context.Context, includeStatus bool) (Inventory, error) {
	var list struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := c.Call(ctx, "session.list", map[string]any{}, &list); err != nil {
		return Inventory{}, err
	}
	sessions := make([]Session, 0, len(list.Sessions))
	terminals := []Terminal{}
	for _, s := range list.Sessions {
		var attached struct {
			View sessionView `json:"view"`
		}
		err := c.Call(ctx, "session.attach", map[string]string{"session_id": s.SessionID}, &attached)
		if IsCode(err, "session_not_found") {
			continue
		}
		if err != nil {
			return Inventory{}, err
		}
		found, err := c.terminalsIn(ctx, attached.View, includeStatus)
		// Detach even after a failure so the server stops sending this
		// connection the session's events.
		detachErr := c.Call(ctx, "session.detach", map[string]string{"session_id": s.SessionID}, nil)
		if IsCode(err, "session_not_found") {
			continue
		}
		if err != nil {
			return Inventory{}, err
		}
		if detachErr != nil && !IsCode(detachErr, "session_not_found") {
			return Inventory{}, detachErr
		}
		sessions = append(sessions, sessionSummary(attached.View))
		terminals = append(terminals, found...)
	}
	return Inventory{Sessions: sessions, Terminals: terminals}, nil
}

func sessionSummary(view sessionView) Session {
	windows := make([]SessionWindow, 0, len(view.Windows))
	for i, w := range view.Windows {
		windows = append(windows, SessionWindow{
			WindowID:       w.WindowID,
			Label:          w.Label,
			Index:          i + 1,
			FocusedBlockID: w.FocusedBlockID,
		})
	}
	return Session{
		SessionID:      view.SessionID,
		Label:          view.Label,
		ActiveWindowID: view.ActiveWindowID,
		Windows:        windows,
	}
}

// ErrTerminalNotFound reports a block that no session's windows hold.
var ErrTerminalNotFound = errors.New("no Rex terminal has that block ID")

// Terminal finds the terminal block blockID. Block IDs are unique across
// a server's sessions. Status enrichment is skipped because attach only needs
// block ownership.
func (c *Client) Terminal(ctx context.Context, blockID string) (Terminal, error) {
	inv, err := c.inventory(ctx, false)
	if err != nil {
		return Terminal{}, err
	}
	for _, t := range inv.Terminals {
		if t.BlockID == blockID {
			return t, nil
		}
	}
	return Terminal{}, fmt.Errorf("%w: %s", ErrTerminalNotFound, blockID)
}

func (c *Client) terminalsIn(ctx context.Context, view sessionView, includeStatus bool) ([]Terminal, error) {
	var found []Terminal
	for i, w := range view.Windows {
		for _, layer := range w.Layers {
			for _, b := range layer.Blocks {
				if b.CreatorName != terminalCreator {
					continue
				}
				detail, err := c.describeTerminal(ctx, view.SessionID, b.BlockID, b.Label, includeStatus)
				if err != nil {
					return nil, err
				}
				found = append(found, Terminal{
					SessionID:    view.SessionID,
					SessionLabel: view.Label,
					WindowID:     w.WindowID,
					WindowLabel:  w.Label,
					WindowIndex:  i + 1,
					BlockID:      b.BlockID,
					Label:        b.Label,
					Title:        detail.Title,
					Program:      detail.Program,
					Cwd:          detail.Cwd,
					Name:         detail.Name,
					Focused:      b.BlockID == w.FocusedBlockID,
					Statuses:     detail.Statuses,
				})
			}
		}
	}
	return found, nil
}

// terminalDetail is what Rex shows about a terminal block.
type terminalDetail struct {
	Name     string                    `json:"name"`
	Title    string                    `json:"title,omitempty"`
	Program  string                    `json:"program,omitempty"`
	Cwd      string                    `json:"cwd,omitempty"`
	Statuses *map[string]ProgramStatus `json:"statuses,omitempty"`
}

// describeTerminal reads a terminal block's title, foreground process, and
// optionally its Program Status records.
func (c *Client) describeTerminal(
	ctx context.Context,
	sessionID, blockID, label string,
	includeStatus bool,
) (terminalDetail, error) {
	var title struct {
		Title string `json:"title"`
	}
	if err := c.blockDetail(ctx, sessionID, blockID, "title", &title); err != nil {
		return terminalDetail{}, err
	}
	var process struct {
		Foreground *struct {
			Name string `json:"name"`
			Cwd  string `json:"cwd"`
		} `json:"foreground"`
		Home string `json:"home"`
	}
	if err := c.blockDetail(ctx, sessionID, blockID, "process", &process); err != nil {
		return terminalDetail{}, err
	}
	detail := terminalDetail{Title: title.Title}
	if fg := process.Foreground; fg != nil {
		detail.Program, detail.Cwd = fg.Name, fg.Cwd
	}
	detail.Name = displayName(detail.Title, detail.Program, detail.Cwd, process.Home, label)
	if includeStatus {
		statuses, err := c.readProgramStatus(ctx, sessionID, blockID)
		if err != nil {
			return terminalDetail{}, err
		}
		detail.Statuses = statuses
	}
	return detail, nil
}

// readProgramStatus reads every OSC 7501 record on a terminal block. When the
// server supports program_status and returns no records, it returns a pointer
// to an empty map so JSON encodes "statuses": {}. When the server lacks the
// method or the block vanished, it returns nil so "statuses" is omitted.
func (c *Client) readProgramStatus(ctx context.Context, sessionID, blockID string) (*map[string]ProgramStatus, error) {
	var reply struct {
		Records []struct {
			ID           string `json:"id"`
			State        string `json:"state"`
			Kind         string `json:"kind"`
			App          string `json:"app"`
			EffectiveApp string `json:"effective_app"`
			Title        string `json:"title"`
			Msg          string `json:"msg"`
			UpdatedAt    string `json:"updated_at"`
		} `json:"records"`
	}
	err := c.BlockCall(ctx, sessionID, blockID, "program_status", map[string]any{}, &reply)
	if err != nil {
		if IsCode(err, "not_found") || IsCode(err, "block_not_found") || IsCode(err, "method_not_found") {
			return nil, nil
		}
		return nil, fmt.Errorf("program_status of %s: %w", blockID, err)
	}
	statuses := make(map[string]ProgramStatus, len(reply.Records))
	for _, r := range reply.Records {
		statuses[r.ID] = ProgramStatus{
			State:        r.State,
			Kind:         r.Kind,
			App:          r.App,
			EffectiveApp: r.EffectiveApp,
			Title:        r.Title,
			Msg:          r.Msg,
			UpdatedAt:    r.UpdatedAt,
		}
	}
	return &statuses, nil
}

// blockDetail calls a terminal block's read-only method. A block that closed
// since the view keeps its row until the next listing, without details, as
// does a block on a server too old to offer the method.
func (c *Client) blockDetail(ctx context.Context, session, block, method string, out any) error {
	err := c.BlockCall(ctx, session, block, method, map[string]any{}, out)
	if err != nil && !IsCode(err, "not_found") && !IsCode(err, "block_not_found") &&
		!IsCode(err, "method_not_found") {
		return fmt.Errorf("%s of %s: %w", method, block, err)
	}
	return nil
}

// displayName names a terminal the way Rex does: by the title its program
// set, else by its foreground program and directory, else by its label.
func displayName(title, program, cwd, home, label string) string {
	if title != "" {
		return title
	}
	if program == "" {
		return label
	}
	if cwd == "" {
		return program
	}
	if home != "" {
		if cwd == home {
			cwd = "~"
		} else if rel, ok := strings.CutPrefix(cwd, strings.TrimSuffix(home, "/")+"/"); ok {
			cwd = "~/" + rel
		}
	}
	return program + " " + cwd
}
