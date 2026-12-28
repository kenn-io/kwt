// Package herdrcore controls local Herdr Core terminals and streams their PTYs.
package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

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

// ErrOutcomeUncertain means Core may have applied a change whose reply was
// lost or unreadable. Inspect the terminals before trying again.
var ErrOutcomeUncertain = errors.New("herdr Core mutation outcome is uncertain")

// uncertainError keeps the original message and cause.
type uncertainError struct{ error }

func (e uncertainError) Unwrap() error        { return e.error }
func (e uncertainError) Is(target error) bool { return target == ErrOutcomeUncertain }

// mutatesCore reports whether a lost reply can hide an applied change.
func mutatesCore(method string) bool {
	switch method {
	case "terminal.run", "terminal.label", "terminal.send", "terminal.kill", "terminal.rm":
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

// Hello describes the generation and capabilities negotiated on this connection.
type Hello struct {
	Generation int      `json:"generation"`
	Framed     bool     `json:"framed"`
	Version    string   `json:"version"`
	Methods    []string `json:"methods"`
	Features   []string `json:"features"`
}

// Client is a single sequential JSON-RPC connection. After Subscribe, only
// Next and Close may be used. Cancellation interrupts the connection.
type Client struct {
	Hello   Hello
	scanner *bufio.Scanner
	writer  io.Writer
	closer  func() error
	id      int
}

// ErrUnavailable indicates that the configured endpoint could not be reached.
var ErrUnavailable = errors.New("herdr Core is unavailable")

// Dial connects to a running local Core and negotiates plain generation 1.
// The caller closes the client. Dial never starts Core.
func Dial(ctx context.Context, socket string) (*Client, error) {
	conn, err := dial(ctx, socket)
	if err != nil {
		return nil, fmt.Errorf("%w at %s; start it and retry: %w", ErrUnavailable, socket, err)
	}
	return NewClient(ctx, conn, conn, conn.Close)
}

// NewClient negotiates plain mode on an existing transport, such as hc
// connect. closeTransport must unblock reads and writes, and is called once
// on handshake failure, cancellation during an operation, or Close.
func NewClient(ctx context.Context, reader io.Reader, writer io.Writer, closeTransport func() error) (*Client, error) {
	s := &Client{scanner: bufio.NewScanner(reader), writer: writer, closer: sync.OnceValue(closeTransport)}
	s.scanner.Buffer(make([]byte, 64*1024), maxPayload)
	if err := s.hello(ctx, false); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Client) hello(ctx context.Context, framed bool) error {
	if err := s.call(ctx, "hello", map[string]any{"generation": 1, "framed": framed}, &s.Hello); err != nil {
		return err
	}
	if s.Hello.Generation != 1 || s.Hello.Framed != framed {
		return fmt.Errorf("unexpected herdr Core handshake: generation %d, framed %t", s.Hello.Generation, s.Hello.Framed)
	}
	return nil
}

// Close releases the transport without affecting any terminal.
func (s *Client) Close() error { return s.closer() }

func (s *Client) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	s.id++
	request, err := requestBytes(s.id, method, params)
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
	return decodeReply(s.scanner.Bytes(), s.id, method, result)
}

func requestBytes(id int, method string, params any) ([]byte, error) {
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

func decodeReply(data []byte, id int, method string, result any) error {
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
	if err := json.Unmarshal(data, &reply); err != nil {
		return noReply(method, fmt.Errorf("herdr Core %s: decode reply: %w", method, err))
	}
	if reply.ID != id {
		return noReply(method, fmt.Errorf("herdr Core %s: reply id %d does not match request %d", method, reply.ID, id))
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
