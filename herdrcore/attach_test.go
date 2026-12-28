package herdrcore_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/herdrcore"
)

// Exercise the public client against an independent generation-1 peer.
func TestAttach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket fixture")
	}
	for _, end := range []string{"exit", "loss", "detach", "disconnect", "cancel", "refused"} {
		t.Run(end, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "hc")
			require.NoError(t, err)
			defer os.RemoveAll(dir)
			socket := filepath.Join(dir, "core.sock")
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", socket)
			require.NoError(t, err)
			defer listener.Close()
			deadline, _ := ctx.Deadline()
			require.NoError(t, listener.(*net.UnixListener).SetDeadline(deadline))

			in := make(chan []byte, 1)
			sizes := make(chan herdrcore.Size, 1)
			var out bytes.Buffer
			var exit *herdrcore.Exit
			done := make(chan error, 1)
			go func() {
				var attachErr error
				exit, attachErr = herdrcore.Attach(ctx, socket, herdrcore.AttachOptions{
					Address: "t1", In: in, Out: &out, Size: herdrcore.Size{Columns: 80, Rows: 24}, Sizes: sizes,
				})
				done <- attachErr
			}()
			conn, err := listener.Accept()
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(deadline))
			reader := bufio.NewReader(conn)
			line, err := reader.ReadBytes('\n')
			require.NoError(t, err)
			require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"method":"hello","params":{"framed":true,"generation":1}}`, string(line))
			_, err = io.WriteString(conn, `{"jsonrpc":"2.0","id":1,"result":{"generation":1,"framed":true,"features":["framed","attach"]}}`+"\n")
			require.NoError(t, err)
			frame := func(ch uint32, kind byte) []byte {
				t.Helper()
				var header [9]byte
				_, err := io.ReadFull(reader, header[:])
				require.NoError(t, err)
				require.Equal(t, ch, binary.LittleEndian.Uint32(header[:]))
				require.Equal(t, kind, header[4])
				length := binary.LittleEndian.Uint32(header[5:])
				require.LessOrEqual(t, length, uint32(16<<20))
				payload := make([]byte, length)
				_, err = io.ReadFull(reader, payload)
				require.NoError(t, err)
				return payload
			}
			send := func(ch uint32, kind byte, data string) {
				t.Helper()
				header := binary.LittleEndian.AppendUint32(nil, ch)
				header = binary.LittleEndian.AppendUint32(append(header, kind), uint32(len(data)))
				_, err := conn.Write(append(header, data...))
				require.NoError(t, err)
			}
			var req struct {
				ID     int
				Method string
				Params struct {
					Terminal   string
					Cols, Rows int
				}
			}
			require.NoError(t, json.Unmarshal(frame(0, 0), &req))
			require.Equal(t, "terminal.attach", req.Method)
			require.Equal(t, 2, req.ID)
			require.Equal(t, "t1", req.Params.Terminal)
			require.Equal(t, 80, req.Params.Cols)
			require.Equal(t, 24, req.Params.Rows)
			if end == "refused" {
				send(0, 0, `{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"gone","data":{"kind":"not_found"}}}`)
				require.True(t, herdrcore.IsKind(<-done, "not_found"))
				return
			}
			send(0, 0, `{"jsonrpc":"2.0","id":2,"result":{"channel":257,"terminal":{"address":"t1"}}}`)
			send(257, 0, "\x1b[H\xff")
			require.Equal(t, []byte{4, 0, 0, 0}, frame(257, 1))
			in <- []byte("a\x00b")
			require.Equal(t, []byte("a\x00b"), frame(257, 0))
			sizes <- herdrcore.Size{Columns: 300, Rows: 40}
			require.Equal(t, []byte{44, 1, 40, 0}, frame(257, 3))
			switch end {
			case "exit":
				send(257, 2, `{"reason":"exited","exit_code":0,"signal":null}`)
			case "loss":
				send(257, 2, `{"reason":"exited","exit_code":null,"signal":15}`)
			case "detach":
				close(in)
				require.Empty(t, frame(257, 2))
			case "disconnect":
				require.NoError(t, conn.Close())
			case "cancel":
				cancel()
			}
			err = <-done
			require.Equal(t, "\x1b[H\xff", out.String())
			switch end {
			case "disconnect":
				require.Error(t, err)
				require.Nil(t, exit)
			case "cancel", "detach":
				require.NoError(t, err)
				require.Nil(t, exit)
			case "exit":
				require.NoError(t, err)
				require.Equal(t, &herdrcore.Exit{Reason: "exited", ExitCode: new(0)}, exit)
			case "loss":
				require.NoError(t, err)
				require.Equal(t, &herdrcore.Exit{Reason: "exited", Signal: new(15)}, exit)
			}
		})
	}
}

func TestAttachCanceledBeforeDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	exit, err := herdrcore.Attach(ctx, filepath.Join(t.TempDir(), "core.sock"), herdrcore.AttachOptions{Address: "t1", Out: io.Discard})
	require.NoError(t, err)
	require.Nil(t, exit)
}
