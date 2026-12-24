package herdrcore

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStreamCreditFailsAfterFinalOutput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sendExit bool
	}{
		{"exit before disconnect", true},
		{"disconnect without exit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			deadline, _ := ctx.Deadline()
			require.NoError(t, peer.SetDeadline(deadline))
			out, writer := io.Pipe()
			defer out.Close()
			done := make(chan error, 1)
			var exit *Exit
			go func() {
				var err error
				exit, err = stream(ctx, client, 1, AttachOptions{Out: writer})
				_ = writer.Close()
				done <- err
			}()

			// net.Pipe writes complete only once read. Hold the viewer's
			// write until the peer has delivered every frame and disconnected.
			require.NoError(t, writeFrame(peer, 1, dataFrame, []byte("last")))
			if tc.sendExit {
				require.NoError(t, writeFrame(peer, 1, closeFrame, []byte(`{"reason":"exited","exit_code":37}`)))
			}
			require.NoError(t, peer.Close())
			output, err := io.ReadAll(out)
			require.NoError(t, err)
			require.Equal(t, "last", string(output))
			err = <-done
			if tc.sendExit {
				require.NoError(t, err)
				require.Equal(t, &Exit{Reason: "exited", ExitCode: new(37)}, exit)
			} else {
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.Nil(t, exit)
			}
		})
	}
}
