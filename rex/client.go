// Package rex reads and attaches to terminals on a Rex server.
//
// Rex has no client that runs inside another terminal. Its CLI manages
// sessions, and its apps draw terminals from WebSocket data connections.
// This package speaks the server's control protocol (rex.control.v1) and
// terminal data protocol (rex.data.terminal.v1) over the server's Unix
// socket or network address, so a terminal program such as Ghosthub can show one Rex terminal.
package rex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	controlProtocol = "rex.control.v1"
	dataProtocol    = "rex.data.terminal.v1"
	// apiRevision is the control API revision this client was written
	// against (Rex 0.1.0-preview.14).
	apiRevision = 12
	// keyedCreateRevision is the revision used for retryable shell creation.
	keyedCreateRevision = 31
	// Rex limits control messages to 1 MiB and data messages to 64 KiB.
	readLimit = 16 << 20

	terminalCreator = "com.superlogical.terminal"
)

// Error is a request that Rex answered with an error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s (%s)", e.Message, e.Code)
}

// Event is one event the server sent this connection: a change in a session
// it attached to, or a server change such as session_destroyed.
type Event struct {
	SessionID string
	Type      string
	Payload   json.RawMessage
}

// EventOverflow is delivered in place of events dropped because the reader
// fell behind. A reader that sees it re-reads whatever it was following.
const EventOverflow = "overflow"

// eventBuffer is how many events wait for a slow reader before the oldest
// are dropped.
const eventBuffer = 256

// ErrDisconnected reports a control connection that the server closed.
var ErrDisconnected = errors.New("lost the connection to the Rex server")

// Client is one control connection to a Rex server.
type Client struct {
	conn   *websocket.Conn
	next   atomic.Uint64
	mu     sync.Mutex
	wait   map[string]chan response
	closed chan struct{}
	events chan Event
	// network reports a server reached at a network address, which may run
	// on another machine with other paths.
	network bool
}

type response struct {
	payload json.RawMessage
	err     error
}

func dial(ctx context.Context, endpoint, path, protocol string) (*websocket.Conn, error) {
	target, client, err := webSocketTarget(endpoint, path)
	if err != nil {
		return nil, err
	}
	// The endpoint names the server. A redirect would send terminal input and
	// commands to another one.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	conn, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPClient:   client,
		Subprotocols: []string{protocol},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("cannot reach the Rex server at %s: %w", endpoint, err)
	}
	conn.SetReadLimit(readLimit)
	return conn, nil
}

// setupTimeout bounds reaching the server and each opening handshake, so
// a server that accepts a connection and then stalls cannot hang kwt. An
// open connection has no limit.
var setupTimeout = 10 * time.Second

// Dial opens a control connection to the server at endpoint.
func Dial(ctx context.Context, endpoint string) (*Client, error) {
	return dialRevision(ctx, endpoint, apiRevision)
}

func dialRevision(ctx context.Context, endpoint string, revision int) (*Client, error) {
	setup, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	conn, err := dial(setup, endpoint, "/api/control", controlProtocol)
	if err != nil {
		return nil, err
	}
	hello, err := json.Marshal(map[string]any{
		"type":         "hello",
		"api_revision": revision,
		"client":       map[string]string{"kind": "cli", "name": "kwt"},
	})
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if err := conn.Write(setup, websocket.MessageText, hello); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex hello: %w", err)
	}
	_, data, err := conn.Read(setup)
	if err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex hello: %w", err)
	}
	var welcome struct {
		Revision int    `json:"api_revision"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
		Error    *Error `json:"error"`
	}
	if err := json.Unmarshal(data, &welcome); err != nil || welcome.Type != "welcome" {
		_ = conn.CloseNow()
		if welcome.Error != nil {
			return nil, welcome.Error
		}
		return nil, fmt.Errorf("unexpected first message from Rex: %.200s", data)
	}
	if revision == keyedCreateRevision && welcome.Revision < revision {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("keyed Rex creation requires API revision %d, server negotiated %d", revision, welcome.Revision)
	}
	c := &Client{
		conn:    conn,
		wait:    map[string]chan response{},
		closed:  make(chan struct{}),
		events:  make(chan Event, eventBuffer),
		network: !strings.HasPrefix(endpoint, "unix://"),
	}
	// The read loop outlives Dial's context; Close ends it.
	go c.read(context.WithoutCancel(ctx))
	return c, nil
}

func (c *Client) read(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		for id, ch := range c.wait {
			ch <- response{err: ErrDisconnected}
			delete(c.wait, id)
		}
		c.mu.Unlock()
		close(c.closed)
		close(c.events)
	}()
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			return
		}
		var msg struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Payload json.RawMessage `json:"payload"`
			Error   *Error          `json:"error"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Type == "event" {
			c.deliver(msg.Payload)
			continue
		}
		if msg.Type != "response" {
			continue
		}
		c.mu.Lock()
		ch := c.wait[msg.ID]
		delete(c.wait, msg.ID)
		c.mu.Unlock()
		if ch == nil {
			continue
		}
		if msg.Error != nil {
			ch <- response{err: msg.Error}
		} else {
			ch <- response{payload: msg.Payload}
		}
	}
}

// Events returns the session events the server sends. Only sessions this
// connection attached to send events. The channel closes with the
// connection.
func (c *Client) Events() <-chan Event {
	return c.events
}

// deliver queues an event without ever blocking the read loop, which also
// completes calls. Rex wraps a session's own events, such as
// session_view_changed, in a session_event; server events such as
// session_destroyed name their session in their payload. Both arrive here
// as one Event. When the queue is full, the oldest events give way to an
// EventOverflow marker and the new event.
func (c *Client) deliver(payload json.RawMessage) {
	var frame struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(payload, &frame) != nil {
		return
	}
	var event Event
	if frame.Type == "session_event" {
		var inner struct {
			SessionID string `json:"session_id"`
			Event     struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"event"`
		}
		if json.Unmarshal(frame.Payload, &inner) != nil {
			return
		}
		event = Event{SessionID: inner.SessionID, Type: inner.Event.Type, Payload: inner.Event.Payload}
	} else {
		var named struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(frame.Payload, &named)
		event = Event{SessionID: named.SessionID, Type: frame.Type, Payload: frame.Payload}
	}
	select {
	case c.events <- event:
		return
	default:
	}
	// Make room for the marker and the new event, which is never the one lost.
	for range 2 {
		select {
		case <-c.events:
		default:
		}
	}
	select {
	case c.events <- Event{Type: EventOverflow}:
	default:
	}
	select {
	case c.events <- event:
	default:
	}
}

// Call sends one request and decodes its payload into result, if result is
// not nil.
func (c *Client) Call(ctx context.Context, method string, payload, result any) error {
	id := strconv.FormatUint(c.next.Add(1), 10)
	request, err := json.Marshal(map[string]any{"type": "request", "id": id, "method": method, "payload": payload})
	if err != nil {
		return err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	c.wait[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
	}
	select {
	case <-c.closed:
		forget()
		return fmt.Errorf("%s: %w", method, ErrDisconnected)
	default:
	}
	if err := c.conn.Write(ctx, websocket.MessageText, request); err != nil {
		forget()
		return fmt.Errorf("%s: %w", method, err)
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return fmt.Errorf("%s: %w", method, r.err)
		}
		if result == nil || len(r.payload) == 0 {
			return nil
		}
		return json.Unmarshal(r.payload, result)
	case <-ctx.Done():
		forget()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// BlockCall calls a method that a terminal block provides, such as write.
func (c *Client) BlockCall(ctx context.Context, sessionID, blockID, method string, args, result any) error {
	payload := map[string]any{"session_id": sessionID, "block_id": blockID}
	if args != nil {
		payload["args"] = args
	}
	return c.Call(ctx, terminalCreator+"."+method, payload, result)
}

// Close ends the control connection. Rex keeps every session running.
func (c *Client) Close() error {
	err := c.conn.Close(websocket.StatusNormalClosure, "")
	<-c.closed
	return err
}

// drop ends the connection without the closing handshake, which a server
// that stopped answering would hold up for seconds.
func (c *Client) drop() {
	_ = c.conn.CloseNow()
	<-c.closed
}

// IsCode reports whether err is a Rex error with code.
func IsCode(err error, code string) bool {
	var rexErr *Error
	return errors.As(err, &rexErr) && rexErr.Code == code
}
