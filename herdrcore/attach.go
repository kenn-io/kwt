package herdrcore

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

// Generation 1 framing: https://github.com/herdrdev/herdr-core/blob/v0.1.23/schema/README.md#framed-mode
const (
	maxPayload  = 16 << 20
	dataFrame   = 0
	creditFrame = 1
	closeFrame  = 2
	resizeFrame = 3
)

// Size is the viewer's grid in character cells.
type Size struct{ Columns, Rows uint16 }

// AttachOptions selects a local terminal and its viewer. Closing In detaches.
// A nil In disables typing. Out must finish writes when the caller cancels.
type AttachOptions struct {
	Address string
	In      <-chan []byte
	Out     io.Writer
	Size    Size
	Sizes   <-chan Size
	// Resumed reconnects without immediately claiming size control.
	Resumed bool
}

// Exit is Core's reason for closing a program's stream. A kept terminal
// can restart on the same address after a loss.
type Exit struct {
	Reason   string `json:"reason"`
	ExitCode *int   `json:"exit_code"`
	Signal   *int   `json:"signal"`
}

// Attach streams terminal input and output over a dedicated local connection.
// Detaching or canceling returns nil, nil and leaves the program running.
// A transport failure returns an error and says nothing about program exit.
func Attach(ctx context.Context, socket string, opts AttachOptions) (*Exit, error) {
	if !ValidAddress(opts.Address) || opts.Out == nil {
		return nil, errors.New("attach requires a local Core terminal address and output writer")
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	conn, err := dial(ctx, socket)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var exit *Exit
	channel, err := openStream(ctx, conn, opts)
	if err == nil {
		exit, err = stream(ctx, conn, channel, opts)
	}
	if ctx.Err() != nil && exit == nil {
		return nil, nil
	}
	return exit, err
}

func openStream(ctx context.Context, conn net.Conn, opts AttachOptions) (uint32, error) {
	// The plain hello reply is the last line. Core cannot send stream bytes
	// until after the framed terminal.attach request.
	client := Client{scanner: bufio.NewScanner(conn), writer: conn, closer: conn.Close}
	if err := client.hello(ctx, true); err != nil {
		return 0, err
	}
	const method = "terminal.attach"
	params := map[string]any{"terminal": opts.Address, "cols": opts.Size.Columns, "rows": opts.Size.Rows, "resumed": opts.Resumed}
	req, err := requestBytes(2, method, params)
	if err != nil {
		return 0, err
	}
	if err := writeFrame(conn, 0, dataFrame, req); err != nil {
		return 0, err
	}
	reply, err := readFrame(conn)
	if err != nil {
		return 0, err
	}
	if reply.channel != 0 || reply.kind != dataFrame {
		return 0, errors.New("expected Core attach reply on channel zero")
	}
	var result struct {
		Channel uint32 `json:"channel"`
	}
	if err := decodeReply(reply.payload, 2, method, &result); err != nil {
		return 0, err
	}
	if result.Channel == 0 {
		return 0, errors.New("missing Core attach channel")
	}
	return result.Channel, nil
}

type frame struct {
	channel uint32
	kind    byte
	payload []byte
}

func readFrame(r io.Reader) (frame, error) {
	var header [9]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return frame{}, err
	}
	length := binary.LittleEndian.Uint32(header[5:])
	if length > maxPayload {
		return frame{}, fmt.Errorf("herdr Core frame exceeds %d bytes", maxPayload)
	}
	f := frame{channel: binary.LittleEndian.Uint32(header[:]), kind: header[4], payload: make([]byte, length)}
	_, err := io.ReadFull(r, f.payload)
	return f, err
}

func writeFrame(w io.Writer, ch uint32, kind byte, payload []byte) error {
	var header [9]byte
	binary.LittleEndian.PutUint32(header[:], ch)
	header[4] = kind
	binary.LittleEndian.PutUint32(header[5:], uint32(len(payload)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

// One reader, one writer. Return credit only for bytes the viewer consumed.
func stream(ctx context.Context, conn net.Conn, ch uint32, opts AttachOptions) (*Exit, error) {
	ctx, cancel := context.WithCancel(ctx)
	frames := make(chan frame)
	done := make(chan struct{})
	var readErr error
	go func() {
		defer close(done)
		for {
			f, err := readFrame(conn)
			if err != nil {
				readErr = err
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				readErr = ctx.Err()
				return
			}
		}
	}()
	defer func() {
		cancel()
		_ = conn.Close()
		<-done
	}()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return nil, fmt.Errorf("herdr Core attach stream: %w", readErr)
		case b, ok := <-opts.In:
			if !ok {
				return nil, writeFrame(conn, ch, closeFrame, nil)
			}
			for len(b) > 0 {
				n := min(len(b), maxPayload)
				if err := writeFrame(conn, ch, dataFrame, b[:n]); err != nil {
					return nil, err
				}
				b = b[n:]
			}
		case size, ok := <-opts.Sizes:
			if !ok {
				opts.Sizes = nil
				continue
			}
			var grid [4]byte
			binary.LittleEndian.PutUint16(grid[:], size.Columns)
			binary.LittleEndian.PutUint16(grid[2:], size.Rows)
			if err := writeFrame(conn, ch, resizeFrame, grid[:]); err != nil {
				return nil, err
			}
		case f := <-frames:
			if f.channel != ch {
				continue
			}
			switch f.kind {
			case dataFrame:
				n, err := opts.Out.Write(f.payload)
				if err != nil {
					return nil, err
				}
				if n != len(f.payload) {
					return nil, io.ErrShortWrite
				}
				var credit [4]byte
				binary.LittleEndian.PutUint32(credit[:], uint32(n))
				if err := writeFrame(conn, ch, creditFrame, credit[:]); err != nil {
					// The reader may already have Core's exit while Out.Write
					// was blocked. Close to interrupt any unfinished read, then
					// take a complete exit without waiting for more network I/O.
					_ = conn.Close()
					select {
					case next := <-frames:
						if next.channel == ch && next.kind == closeFrame && len(next.payload) != 0 {
							return decodeExit(next.payload)
						}
					case <-done:
					}
					return nil, err
				}
			case closeFrame:
				if len(f.payload) == 0 {
					return nil, nil
				}
				return decodeExit(f.payload)
			}
		}
	}
}

func decodeExit(payload []byte) (*Exit, error) {
	var exit Exit
	if err := json.Unmarshal(payload, &exit); err != nil {
		return nil, err
	}
	if exit.Reason == "" {
		return nil, errors.New("missing Core stream close reason")
	}
	return &exit, nil
}
