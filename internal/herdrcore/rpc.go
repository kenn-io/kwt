package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrOutcomeUncertain means Core may have applied a mutation. Inspect before retrying.
var ErrOutcomeUncertain = errors.New("herdr Core mutation outcome is uncertain")

// Keep the original diagnostic and cause for non-JSON callers.
type uncertainError struct{ error }

func (e uncertainError) Unwrap() error        { return e.error }
func (e uncertainError) Is(target error) bool { return target == ErrOutcomeUncertain }

// mutatesCore reports whether a lost reply can hide an applied mutation.
func mutatesCore(method string) bool {
	switch method {
	case "terminal.run", "terminal.label", "terminal.kill", "terminal.rm":
		return true
	}
	return false
}

func noReply(method string, err error) error {
	if mutatesCore(method) {
		return uncertainError{err}
	}
	return err
}

// RPCError is an error Core returned for one call. Kind is Core's stable
// error kind, such as not_found, name_taken or live.
type RPCError struct {
	Method  string
	Code    int
	Message string
	Kind    string
	Hint    string
}

func (e *RPCError) Error() string {
	message := fmt.Sprintf("herdr Core %s: %s", e.Method, e.Message)
	if e.Kind != "" {
		message += " (" + e.Kind + ")"
	}
	if e.Hint != "" {
		message += "; " + e.Hint
	}
	return message
}

// IsKind reports whether err carries Core's error kind.
func IsKind(err error, kind string) bool {
	failure, ok := errors.AsType[*RPCError](err)
	return ok && failure.Kind == kind
}

// session is one JSON-RPC conversation with Core, over its socket or
// hc connect. Core answers each newline-delimited request in order.
type session struct {
	scanner *bufio.Scanner
	writer  io.Writer
	closer  func() error
	id      int
}

const protocolGeneration = 1

func newSession(ctx context.Context, reader io.Reader, writer io.Writer, closer func() error) (*session, error) {
	s := &session{scanner: bufio.NewScanner(reader), writer: writer, closer: closer}
	s.scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var hello struct {
		Generation int  `json:"generation"`
		Framed     bool `json:"framed"`
	}
	if err := s.call(ctx, "hello", map[string]any{"generation": protocolGeneration}, &hello); err != nil {
		_ = s.close()
		return nil, err
	}
	if hello.Generation != protocolGeneration || hello.Framed {
		_ = s.close()
		return nil, fmt.Errorf("herdr Core speaks protocol generation %d; kwt requires %d", hello.Generation, protocolGeneration)
	}
	return s, nil
}

func (s *session) close() error { return s.closer() }

// call sends one request and decodes its result. The caller's context bounds
// the whole session: its cancellation closes the transport.
func (s *session) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.id++
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if n, err := s.writer.Write(append(request, '\n')); err != nil {
		err = fmt.Errorf("herdr Core %s: %w", method, contextOr(ctx, err))
		if n == 0 {
			return err
		}
		return noReply(method, err)
	}
	if !s.scanner.Scan() {
		err := s.scanner.Err()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return noReply(method, fmt.Errorf("herdr Core %s: connection closed: %w", method, contextOr(ctx, err)))
	}
	var reply struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Kind string `json:"kind"`
				Hint string `json:"hint"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(s.scanner.Bytes(), &reply); err != nil {
		return noReply(method, fmt.Errorf("herdr Core %s: decode reply: %w", method, err))
	}
	if reply.ID != s.id {
		return noReply(method, fmt.Errorf("herdr Core %s: reply id %d does not match request %d", method, reply.ID, s.id))
	}
	if reply.Error != nil {
		return &RPCError{Method: method, Code: reply.Error.Code, Message: reply.Error.Message, Kind: reply.Error.Data.Kind, Hint: reply.Error.Data.Hint}
	}
	if len(reply.Result) == 0 && mutatesCore(method) {
		return noReply(method, fmt.Errorf("herdr Core %s: missing result", method))
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(reply.Result, result); err != nil {
		return noReply(method, fmt.Errorf("herdr Core %s: decode result: %w", method, err))
	}
	return nil
}

// contextOr reports the context's error when cancellation closed the transport.
func contextOr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

type terminalList struct {
	Terminals []Terminal    `json:"terminals"`
	Machines  []machineView `json:"machines"`
}

type machineView struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// machineConnected accepts only a connected machine of that name.
func machineConnected(machines []machineView, name string) error {
	for _, m := range machines {
		if m.Name == name {
			if m.State == "connected" {
				return nil
			}
			return fmt.Errorf("Core machine %q is %s", name, m.State)
		}
	}
	return fmt.Errorf("Core machine %q is missing", name)
}

// A connected machine can have no terminals, even when it disconnects
// without a terminal event. Check its state on the listing connection.
func (s *session) checkMachine(ctx context.Context, name string) error {
	var reply struct {
		Machines []machineView `json:"machines"`
	}
	if err := s.call(ctx, "machine.list", map[string]any{}, &reply); err != nil {
		return fmt.Errorf("check Core machine %q: %w", name, err)
	}
	return machineConnected(reply.Machines, name)
}

// checkSnapshot requires the machine to be connected in the terminal.list
// reply itself, then on machine.list, so the inventory and state are paired.
func (s *session) checkSnapshot(ctx context.Context, name string, machines []machineView) error {
	if err := machineConnected(machines, name); err != nil {
		return err
	}
	return s.checkMachine(ctx, name)
}

func (s *session) list(ctx context.Context, opts ListOptions) ([]Terminal, error) {
	var list terminalList
	params := map[string]any{"all": opts.All}
	if !opts.IncludeUnmanaged {
		params["labels"] = map[string]string{labelManaged: "true"}
	}
	if err := s.call(ctx, "terminal.list", params, &list); err != nil {
		return nil, err
	}
	if opts.Machine != "" {
		if err := s.checkSnapshot(ctx, opts.Machine, list.Machines); err != nil {
			return nil, err
		}
	}
	result := make([]Terminal, 0, len(list.Terminals))
	for _, terminal := range list.Terminals {
		if !opts.matches(terminal.Address) || (!opts.All && terminal.State == "finished") ||
			(!opts.IncludeUnmanaged && terminal.Labels[labelManaged] != "true") {
			continue
		}
		result = append(result, terminal)
	}
	return result, nil
}

// managed lists kwt-managed terminals on this machine, finished ones included.
func (s *session) managed(ctx context.Context) ([]Terminal, error) {
	return s.list(ctx, ListOptions{All: true})
}

func (s *session) get(ctx context.Context, address string) (*Terminal, error) {
	if !ValidAddress(address) {
		return nil, fmt.Errorf("a local Core terminal address is required")
	}
	var terminal Terminal
	if err := s.call(ctx, "terminal.get", map[string]string{"terminal": address}, &terminal); err != nil {
		return nil, err
	}
	if terminal.Address != address {
		return nil, fmt.Errorf("herdr Core returned terminal %q for %q", terminal.Address, address)
	}
	return &terminal, nil
}

func (s *session) run(ctx context.Context, params map[string]any) (*Terminal, error) {
	var terminal Terminal
	if err := s.call(ctx, "terminal.run", params, &terminal); err != nil {
		return nil, err
	}
	if !ValidAddress(terminal.Address) {
		return nil, uncertainError{fmt.Errorf("herdr Core returned an invalid launch record")}
	}
	return &terminal, nil
}

func (s *session) kill(ctx context.Context, address string) error {
	return s.call(ctx, "terminal.kill", map[string]string{"terminal": address}, nil)
}

func (s *session) subscribe(ctx context.Context) error {
	return s.call(ctx, "events.subscribe", map[string]any{}, nil)
}

func (s *session) changes(ctx context.Context, opts ListOptions, dirty, heartbeat chan<- struct{}, onNotification func()) error {
	for {
		if !s.scanner.Scan() {
			err := s.scanner.Err()
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("herdr Core events: connection closed: %w", contextOr(ctx, err))
		}
		var message struct {
			Method string `json:"method"`
			Params struct {
				Type     string `json:"type"`
				Terminal string `json:"terminal"`
			} `json:"params"`
		}
		if err := json.Unmarshal(s.scanner.Bytes(), &message); err != nil {
			return fmt.Errorf("herdr Core events: decode notification: %w", err)
		}
		var notify chan<- struct{}
		switch {
		case message.Method == "heartbeat":
			notify = heartbeat
		case message.Method == "missed" ||
			(message.Method == "event" && opts.matches(message.Params.Terminal) &&
				message.Params.Type != "size" && message.Params.Type != "foreground"):
			notify = dirty
		}
		select {
		case notify <- struct{}{}:
		default:
		}
		if onNotification != nil {
			onNotification()
		}
	}
}

// remove deletes a finished record. A record already gone is not an error.
func (s *session) remove(ctx context.Context, address string) error {
	err := s.call(ctx, "terminal.rm", map[string]string{"terminal": address}, nil)
	if IsKind(err, "not_found") {
		return nil
	}
	return err
}
