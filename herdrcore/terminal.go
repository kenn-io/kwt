package herdrcore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
)

// Terminal is the part of Core's terminal record clients use. Addresses are
// immutable Core identities; names and labels are selection aids.
type Terminal struct {
	Address   string            `json:"address"`
	Name      string            `json:"name,omitempty"`
	Title     string            `json:"title,omitempty"`
	Turn      uint64            `json:"turn"`
	Labels    map[string]string `json:"labels"`
	Argv      []string          `json:"argv,omitempty"`
	Directory string            `json:"cwd"`
	State     string            `json:"state"`
	Keep      bool              `json:"keep"`
	Reason    string            `json:"reason"`
	CreatedMS int64             `json:"created_ms"`
	ExitCode  *int              `json:"exit_code,omitempty"`
	Signal    *int              `json:"signal,omitempty"`
	PID       *int              `json:"pid,omitempty"`
	StatusMS  *uint64           `json:"status_ms,omitempty"`
	Reported  bool              `json:"reported"`
	Status    *Status           `json:"status,omitempty"`
	Records   map[string]Status `json:"records,omitempty"`
}

// Status is the program's own reported state, when Core has one.
type Status struct {
	App      string `json:"app,omitempty"`
	State    string `json:"state"`
	Kind     string `json:"kind,omitempty"`
	Msg      string `json:"msg,omitempty"`
	Title    string `json:"title,omitempty"`
	Progress *uint8 `json:"progress,omitempty"`
}

// Local addresses have a leading nonzero digit followed by Core's base-30 alphabet.
var localAddress = regexp.MustCompile(`^t[1-9][0-9bcdfghjkmnpqrstvwxyz]*$`)

// ValidAddress excludes names and terminals on connected machines.
func ValidAddress(address string) bool { return localAddress.MatchString(address) }

// RunOptions starts a local program, or Core's default shell when Argv is empty.
type RunOptions struct {
	Argv         []string          `json:"argv,omitempty"`
	Directory    string            `json:"cwd,omitempty"`
	Name         string            `json:"name,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Keep         bool              `json:"keep,omitempty"`
	RemoveOnExit bool              `json:"rm,omitempty"`
	NoParent     bool              `json:"no_parent,omitempty"`
	NoNotify     bool              `json:"no_notify,omitempty"`
}

// Run starts one program. A transport error can leave its outcome unknown.
func (s *Client) Run(ctx context.Context, opts RunOptions) (*Terminal, error) {
	var terminal Terminal
	if err := s.call(ctx, "terminal.run", opts, &terminal); err != nil {
		return nil, err
	}
	if !ValidAddress(terminal.Address) {
		return nil, uncertainError{fmt.Errorf("herdr Core returned an invalid launch record")}
	}
	return &terminal, nil
}

// List returns matching local terminals. Set all to include finished records.
func (s *Client) List(ctx context.Context, all bool, labels map[string]string) ([]Terminal, error) {
	var list Snapshot
	params := map[string]any{"all": all}
	if len(labels) > 0 {
		params["labels"] = labels
	}
	if err := s.call(ctx, "terminal.list", params, &list); err != nil {
		return nil, err
	}
	return localTerminals(list.Terminals, labels), nil
}

func localTerminals(terminals []Terminal, labels map[string]string) []Terminal {
	return slices.DeleteFunc(terminals, func(t Terminal) bool {
		for key, value := range labels {
			if v, ok := t.Labels[key]; !ok || v != value {
				return true
			}
		}
		return !ValidAddress(t.Address)
	})
}

func (s *Client) target(ctx context.Context, method, address string, params map[string]any, result any) error {
	if !ValidAddress(address) {
		return fmt.Errorf("a local Core terminal address is required")
	}
	params["terminal"] = address
	return s.call(ctx, method, params, result)
}

// Get returns the live or finished record at address.
func (s *Client) Get(ctx context.Context, address string) (*Terminal, error) {
	var terminal Terminal
	if err := s.target(ctx, "terminal.get", address, map[string]any{}, &terminal); err != nil {
		return nil, err
	}
	if terminal.Address != address {
		return nil, fmt.Errorf("herdr Core returned terminal %q for %q", terminal.Address, address)
	}
	return &terminal, nil
}

// Label updates the supplied labels and returns the changed record. Empty
// values remove labels.
func (s *Client) Label(ctx context.Context, address string, labels map[string]string) (*Terminal, error) {
	var terminal Terminal
	if err := s.target(ctx, "terminal.label", address, map[string]any{"labels": labels}, &terminal); err != nil {
		return nil, err
	}
	return &terminal, nil
}

// Send delivers a message to the terminal.
func (s *Client) Send(ctx context.Context, address, text string) error {
	return s.target(ctx, "terminal.send", address, map[string]any{"text": text}, nil)
}

// Kill ends a terminal's program.
func (s *Client) Kill(ctx context.Context, address string) error {
	return s.target(ctx, "terminal.kill", address, map[string]any{}, nil)
}

// Remove deletes a finished record. A record already gone is not an error.
func (s *Client) Remove(ctx context.Context, address string) error {
	err := s.target(ctx, "terminal.rm", address, map[string]any{}, nil)
	if IsKind(err, "not_found") {
		return nil
	}
	return err
}

// Snapshot is the starting point of an event subscription.
type Snapshot struct {
	Seq       uint64     `json:"seq"`
	Terminals []Terminal `json:"terminals"`
}

// Subscribe dedicates this connection to changes after the returned snapshot.
func (s *Client) Subscribe(ctx context.Context, labels map[string]string) (Snapshot, error) {
	params := map[string]any{}
	if len(labels) > 0 {
		params["labels"] = labels
	}
	var snapshot Snapshot
	if err := s.call(ctx, "events.subscribe", params, &snapshot); err != nil {
		return Snapshot{}, err
	}
	snapshot.Terminals = localTerminals(snapshot.Terminals, labels)
	return snapshot, nil
}

// Event describes one local change. For type "missed", replace the listing
// with Terminals and discard changes through Seq.
type Event struct {
	Seq       uint64          `json:"seq"`
	Type      string          `json:"type"`
	Terminal  string          `json:"terminal"`
	Data      json.RawMessage `json:"data"`
	Terminals []Terminal      `json:"terminals"`
}

// Next reads the next local terminal event or replacement snapshot.
func (s *Client) Next(ctx context.Context) (Event, error) {
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	for s.scanner.Scan() {
		var msg struct {
			Method string `json:"method"`
			Params Event  `json:"params"`
		}
		if err := json.Unmarshal(s.scanner.Bytes(), &msg); err != nil {
			return Event{}, fmt.Errorf("herdr Core events: decode notification: %w", err)
		}
		event := msg.Params
		if msg.Method == "missed" {
			event.Type = "missed"
			event.Terminals = localTerminals(event.Terminals, nil)
			return event, nil
		}
		if msg.Method == "event" && ValidAddress(event.Terminal) {
			return event, nil
		}
	}
	err := s.scanner.Err()
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return Event{}, fmt.Errorf("herdr Core events: connection closed: %w", contextOr(ctx, err))
}
