package herdrcore_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/herdrcore"
	fake "go.kenn.io/kwt/internal/herdrcore"
)

func TestLocalTerminalLifecycle(t *testing.T) {
	ctx := t.Context()
	server := fake.StartFakeCore(t)
	client, err := herdrcore.Dial(ctx, server.Socket())
	require.NoError(t, err)
	defer client.Close()
	require.Equal(t, 1, client.Hello.Generation)
	labels := map[string]string{"workspace": "sample"}
	opts := herdrcore.RunOptions{Name: "shell", Argv: []string{"sh"}, Directory: "/repo", Labels: labels, Keep: true}
	terminal, err := client.Run(ctx, opts)
	require.NoError(t, err)
	require.True(t, terminal.Keep)
	require.Equal(t, opts.Argv, terminal.Argv)
	_, err = client.Run(ctx, opts)
	require.True(t, herdrcore.IsKind(err, "name_taken"), "%v", err)
	labeled, err := client.Label(ctx, terminal.Address, map[string]string{"title": "Shell"})
	require.NoError(t, err)
	require.Equal(t, "Shell", labeled.Labels["title"])
	found, err := client.Get(ctx, terminal.Address)
	require.NoError(t, err)
	require.Equal(t, "Shell", found.Labels["title"])
	server.Add(fake.Terminal{Address: "remote/t1", Labels: labels})
	server.Add(fake.Terminal{Name: "unrelated"})
	require.Error(t, client.Kill(ctx, "remote/t1"))
	require.Zero(t, server.Calls("terminal.kill"))
	require.NoError(t, client.Kill(ctx, terminal.Address))
	listed, err := client.List(ctx, true, labels)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, terminal.Address, listed[0].Address)
	require.Equal(t, "killed", listed[0].Reason)
	require.NoError(t, client.Remove(ctx, terminal.Address))
	require.NoError(t, client.Remove(ctx, terminal.Address))
}

func TestSubscribeLocalChangesAndMissedSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	server := fake.StartFakeCore(t)
	client, err := herdrcore.Dial(ctx, server.Socket())
	require.NoError(t, err)
	defer client.Close()
	labels := map[string]string{"workspace": "demo", "kind": "shell"}
	server.Add(fake.Terminal{Address: "t1", Labels: labels, State: "finished"})
	server.Add(fake.Terminal{Address: "t2", Labels: map[string]string{"workspace": "demo"}})
	server.Add(fake.Terminal{Address: "other/t2", Labels: labels})
	snapshot, err := client.Subscribe(ctx, labels)
	require.NoError(t, err)
	require.Len(t, snapshot.Terminals, 1)
	require.Equal(t, "t1", snapshot.Terminals[0].Address)
	server.Emit("event", map[string]any{"seq": 1, "terminal": "t2", "type": "finished"})
	server.Emit("event", map[string]any{"seq": 2, "terminal": "other/t2", "type": "finished"})
	server.Emit("event", map[string]any{"seq": 3, "terminal": "t1", "type": "lost"})
	event, err := client.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, "lost", event.Type)
	require.Equal(t, "t1", event.Terminal)

	// An unfiltered subscriber on the same Core must also see t2.
	all, err := herdrcore.Dial(ctx, server.Socket())
	require.NoError(t, err)
	defer all.Close()
	initial, err := all.Subscribe(ctx, nil)
	require.NoError(t, err)
	require.Len(t, initial.Terminals, 2)

	server.Add(fake.Terminal{Address: "t3", Labels: labels})
	server.Emit("missed", map[string]any{"seq": 5})
	event, err = client.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, "missed", event.Type)
	require.Equal(t, uint64(5), event.Seq)
	require.Len(t, event.Terminals, 2)
	require.Equal(t, "t1", event.Terminals[0].Address)
	require.Equal(t, "t3", event.Terminals[1].Address)
	unfiltered, err := all.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, "missed", unfiltered.Type)
	require.Equal(t, event.Seq, unfiltered.Seq)
	require.Len(t, unfiltered.Terminals, 3)
	require.Equal(t, "t2", unfiltered.Terminals[1].Address)
}

func TestFilteredSubscription(t *testing.T) {
	const replies = `{"jsonrpc":"2.0","id":1,"result":{"version":"0.1.23","generation":1,"features":["attach","events"],"methods":["terminal.run"]}}
{"jsonrpc":"2.0","id":2,"result":{"seq":10,"terminals":[{"address":"t2","labels":{"workspace":"demo"}},{"address":"other/t1","labels":{"workspace":"demo"}}]}}
{"jsonrpc":"2.0","method":"heartbeat","params":{"seq":10}}
{"jsonrpc":"2.0","method":"event","params":{"seq":11,"type":"finished","terminal":"t2","data":{"reason":"holder_lost"}}}
`
	var sent bytes.Buffer
	c, err := herdrcore.NewClient(t.Context(), strings.NewReader(replies), &sent, func() error { return nil })
	require.NoError(t, err)
	defer c.Close()
	require.Contains(t, c.Hello.Features, "attach")
	require.Contains(t, c.Hello.Methods, "terminal.run")
	snapshot, err := c.Subscribe(t.Context(), map[string]string{"workspace": "demo"})
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":2,"method":"events.subscribe","params":{"labels":{"workspace":"demo"}}}`, strings.Split(sent.String(), "\n")[1])
	require.Equal(t, uint64(10), snapshot.Seq)
	require.Len(t, snapshot.Terminals, 1)
	require.Equal(t, "t2", snapshot.Terminals[0].Address)
	event, err := c.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, "finished", event.Type)
	require.JSONEq(t, `{"reason":"holder_lost"}`, string(event.Data))
}
