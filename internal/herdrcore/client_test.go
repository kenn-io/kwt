package herdrcore

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// standaloneClient talks to fake through the same session code hc connect uses.
func standaloneClient(t *testing.T, fake *FakeCore) (*Client, *[]string) {
	var attached []string
	return &Client{
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return newSession(ctx, connection, connection, func() error {
				stop()
				return connection.Close()
			})
		},
		attach: func(_ context.Context, _ []string, address string) error {
			attached = append(attached, address)
			return nil
		},
	}, &attached
}

func TestWatchListsAgainOnChange(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listings := make(chan []Terminal, 4)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, false, false, func(terminals []Terminal) error {
			listings <- terminals
			return nil
		})
	}()
	select {
	case got := <-listings:
		if len(got) != 1 || got[0].Address != managed.Address || got[0].Status != nil {
			t.Fatalf("initial listing: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initial listing timed out")
	}
	fake.Update(managed.Address, func(terminal *Terminal) {
		terminal.Status = &Status{State: "blocked"}
	})
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	select {
	case got := <-listings:
		if got[0].Status == nil || got[0].Status.State != "blocked" {
			t.Fatalf("changed listing: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("changed listing timed out")
	}
	fake.Emit("event", map[string]any{"type": "status", "terminal": "work/t7"})
	fake.Emit("heartbeat", map[string]any{"seq": 2})
	select {
	case got := <-listings:
		t.Fatalf("unexpected listing after ignored notifications: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	fake.Emit("missed", map[string]any{"seq": 3})
	select {
	case <-listings:
	case <-time.After(2 * time.Second):
		t.Fatal("missed listing timed out")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Watch error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not stop after cancellation")
	}
}

func TestWatchCoalescesChanges(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	initial := make(chan struct{})
	secondStarted := make(chan struct{})
	third := make(chan struct{})
	release := make(chan struct{})
	var callbackCount int
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, false, false, func(terminals []Terminal) error {
			callbackCount++
			switch callbackCount {
			case 1:
				if len(terminals) != 1 || terminals[0].Address != managed.Address {
					return errors.New("unexpected initial listing")
				}
				close(initial)
			case 2:
				close(secondStarted)
				<-release
			case 3:
				close(third)
			}
			return nil
		})
	}()

	select {
	case <-initial:
	case <-time.After(2 * time.Second):
		t.Fatal("initial listing timed out")
	}
	fake.Emit("event", map[string]any{"terminal": managed.Address})
	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first changed listing timed out")
	}
	for range 50 {
		fake.Emit("event", map[string]any{"terminal": managed.Address})
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	select {
	case <-third:
	case <-time.After(2 * time.Second):
		t.Fatal("coalesced listing timed out")
	}
	time.Sleep(100 * time.Millisecond)
	if got := fake.Calls("terminal.list"); got != 3 {
		t.Fatalf("terminal.list calls = %d, want 3", got)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Watch error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not stop after cancellation")
	}
}

func TestWatchEndsWhenCoreGoes(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	listings := make(chan []Terminal, 1)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func(terminals []Terminal) error {
			listings <- terminals
			return nil
		})
	}()
	select {
	case <-listings:
	case <-time.After(2 * time.Second):
		t.Fatal("initial listing timed out")
	}
	fake.Stop()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("Watch error = %v, want Core disconnect", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not stop when Core stopped")
	}
}

func TestRunLaunchesCommandThroughCredentialHelper(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	terminal, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo with spaces", Identifier: "auth", Context: "build", Command: "npm run dev", ProtectedNames: []string{"CUSTOM_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	stored := fake.Terminals()
	if len(stored) != 1 || stored[0].Address != terminal.Address {
		t.Fatalf("launched %+v, Core holds %+v", terminal, stored)
	}
	want := []string{"/opt/kwt", "herdr", "_run-command", "--strip", "CUSTOM_TOKEN", "--", "npm run dev"}
	if !slices.Equal(stored[0].Argv, want) || stored[0].Directory != "/repo with spaces" {
		t.Fatalf("argv %q cwd %q", stored[0].Argv, stored[0].Directory)
	}
	if stored[0].Identifier() != "auth" || stored[0].Context() != "build" || stored[0].Labels[labelManaged] != "true" {
		t.Fatalf("labels %v", stored[0].Labels)
	}
}

// A standalone terminal labeled as a workspace would block worktree removal
// and could be mistaken for a workspace.
func TestRunRefusesWorkspaceContexts(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	for _, context := range []string{ContextWorkspace, ContextProtectedWorkspace} {
		if _, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo", Context: context, Command: "true"}); err == nil {
			t.Fatalf("context %q accepted", context)
		}
	}
	if fake.Calls("terminal.run") != 0 {
		t.Fatal("reserved context reached Core")
	}
}

func TestTerminalUnmarshalsCoreListPayload(t *testing.T) {
	const payload = `{
		"address": "t7",
		"labels": {},
		"argv": [],
		"cwd": "/repo",
		"state": "live",
		"created_ms": 1,
		"screen": "exact",
		"cols": 80,
		"rows": 24,
		"title": "Claude Code",
		"turn": 3,
		"status": {"state": "blocked", "kind": "permission", "msg": "Allow access?", "title": "Permission required"},
		"records": {"kwt": {"state": "working", "app": "claude", "kind": null}}
	}`

	var terminal Terminal
	if err := json.Unmarshal([]byte(payload), &terminal); err != nil {
		t.Fatal(err)
	}
	if terminal.Title != "Claude Code" || terminal.Turn != 3 {
		t.Fatalf("terminal title/turn = %q/%d", terminal.Title, terminal.Turn)
	}
	if terminal.Status == nil {
		t.Fatal("terminal status is nil")
	}
	if got := *terminal.Status; got.State != "blocked" || got.Kind != "permission" || got.Msg != "Allow access?" || got.Title != "Permission required" {
		t.Fatalf("terminal status = %+v", got)
	}
	record, ok := terminal.Records["kwt"]
	if !ok {
		t.Fatal("kwt record missing")
	}
	if record.State != "working" || record.App != "claude" || record.Kind != "" {
		t.Fatalf("kwt record = %+v", record)
	}
}

func TestListReturnsManagedAndUnmanagedTerminals(t *testing.T) {
	fake := StartFakeCore(t)
	managed := map[string]string{labelManaged: "true"}
	live := fake.Add(Terminal{Labels: managed})
	finished := fake.Add(Terminal{Labels: managed, State: "finished"})
	fake.Add(Terminal{Labels: map[string]string{"owner": "someone-else"}})
	fake.Add(Terminal{Address: "work/t7", Labels: managed})
	client, _ := standaloneClient(t, fake)

	current, err := client.List(t.Context(), false, false)
	if err != nil || len(current) != 1 || current[0].Address != live.Address {
		t.Fatalf("live list %+v: %v", current, err)
	}
	all, err := client.List(t.Context(), true, false)
	if err != nil || len(all) != 2 || all[1].Address != finished.Address {
		t.Fatalf("full list %+v: %v", all, err)
	}
	unmanaged, err := client.List(t.Context(), false, true)
	if err != nil || len(unmanaged) != 2 || unmanaged[1].Address != "t3" {
		t.Fatalf("unmanaged list %+v: %v", unmanaged, err)
	}
}

func TestResolveExactAddressWinsAndAmbiguityFails(t *testing.T) {
	terminals := []Terminal{{Address: "t1", Labels: map[string]string{labelIdentifier: "auth"}}, {Address: "t2", Labels: map[string]string{labelIdentifier: "auth-tests"}}}
	got, err := Resolve(terminals, "t1")
	if err != nil || got.Address != "t1" {
		t.Fatal(got, err)
	}
	if _, err := Resolve(terminals, "auth"); err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("ambiguous pattern: %v", err)
	}
	if got, err := Resolve(terminals, "TESTS"); err != nil || got.Address != "t2" {
		t.Fatalf("case-insensitive match: %v %v", got, err)
	}
	if _, err := Resolve(terminals, "missing"); err == nil {
		t.Fatal("unmatched pattern resolved")
	}
}

func TestKillStopsAndRemovesRecords(t *testing.T) {
	fake := StartFakeCore(t)
	managed := map[string]string{labelManaged: "true"}
	live := fake.Add(Terminal{Labels: managed})
	finished := fake.Add(Terminal{Labels: managed, State: "finished"})
	client, _ := standaloneClient(t, fake)
	for _, terminal := range []Terminal{live, finished} {
		if err := client.Kill(t.Context(), terminal.Address); err != nil {
			t.Fatalf("kill %s: %v", terminal.Address, err)
		}
	}
	if left := fake.Terminals(); len(left) != 0 || fake.Calls("terminal.kill") != 1 {
		t.Fatalf("records %+v kills %d", left, fake.Calls("terminal.kill"))
	}
}

func TestKillRefusesUnmanagedTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	other := fake.Add(Terminal{})
	client, _ := standaloneClient(t, fake)
	if err := client.Kill(t.Context(), other.Address); err == nil {
		t.Fatal("killed a terminal kwt does not manage")
	}
	if fake.Calls("terminal.kill") != 0 || len(fake.Terminals()) != 1 {
		t.Fatal("unmanaged terminal changed")
	}
}

func TestRenameSetsIdentifierLabel(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true", labelIdentifier: "build"}})
	client, _ := standaloneClient(t, fake)
	if err := client.Rename(t.Context(), managed.Address, "api"); err != nil {
		t.Fatal(err)
	}
	stored := fake.Terminals()[0]
	if stored.Identifier() != "api" {
		t.Fatalf("labels changed incorrectly: %v", stored.Labels)
	}
	if fake.Calls("terminal.label") != 1 {
		t.Fatalf("terminal.label calls: %d", fake.Calls("terminal.label"))
	}
}

func TestRenameRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		value   string
		wantErr string
	}{
		{name: "unmanaged", labels: map[string]string{}, value: "api", wantErr: "not a kwt-managed terminal"},
		{name: "workspace", labels: map[string]string{labelManaged: "true", labelContext: ContextWorkspace}, value: "api", wantErr: "workspace terminals cannot be renamed"},
		{name: "protected workspace", labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}, value: "api", wantErr: "workspace terminals cannot be renamed"},
		{name: "blank", labels: map[string]string{labelManaged: "true"}, value: "  ", wantErr: "a non-empty identifier is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Labels: tc.labels})
			client, _ := standaloneClient(t, fake)
			err := client.Rename(t.Context(), terminal.Address, tc.value)
			if err == nil {
				t.Fatal("Rename succeeded")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Rename error %q does not contain %q", err, tc.wantErr)
			}
			if fake.Calls("terminal.label") != 0 {
				t.Fatalf("rejected rename reached Core: %d calls", fake.Calls("terminal.label"))
			}
		})
	}
}

func TestAttachRefusesFinishedTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	finished := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}, State: "finished"})
	client, attached := standaloneClient(t, fake)
	if err := client.Attach(t.Context(), finished.Address); err == nil || len(*attached) != 0 {
		t.Fatalf("attached to finished terminal: %v %v", err, *attached)
	}
}

func TestStrippedEnvironmentRemovesCredentials(t *testing.T) {
	t.Setenv("KWT_GITHUB_TOKEN", "synthetic-builtin")
	t.Setenv("CUSTOM_TOKEN", "synthetic-custom")
	for _, entry := range strippedEnvironment([]string{"CUSTOM_TOKEN"}) {
		name, _, _ := strings.Cut(entry, "=")
		if name == "CUSTOM_TOKEN" || name == "KWT_GITHUB_TOKEN" {
			t.Fatalf("protected variable inherited: %s", name)
		}
	}
}
