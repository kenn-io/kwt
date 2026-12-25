package herdrcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	hc "go.kenn.io/kwt/herdrcore"
)

// standaloneClient talks to fake through the same session code hc connect uses.
func standaloneClient(t *testing.T, fake *FakeCore) (*Client, *[]string) {
	var attached []string
	return &Client{
		connect: func(ctx context.Context, _ []string) (*hc.Client, error) {
			return hc.Dial(ctx, fake.Socket())
		},
		attach: func(_ context.Context, _ []string, address string) error {
			attached = append(attached, address)
			return nil
		},
	}, &attached
}

// await fails the test unless ch delivers within two seconds.
func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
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
	if got := await(t, listings); len(got) != 1 || got[0].Address != managed.Address || got[0].Status != nil {
		t.Fatalf("initial listing: %+v", got)
	}
	fake.Update(managed.Address, func(terminal *Terminal) { terminal.Status = &Status{State: "blocked"} })
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	if got := await(t, listings); got[0].Status == nil || got[0].Status.State != "blocked" {
		t.Fatalf("changed listing: %+v", got)
	}
	progress := uint8(50)
	fake.Update(managed.Address, func(terminal *Terminal) { terminal.Status.Progress = &progress })
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	if got := await(t, listings); got[0].Status == nil || got[0].Status.Progress == nil || *got[0].Status.Progress != 50 || got[0].StatusMS != nil {
		t.Fatalf("progress listing: %+v", got)
	}
	fake.Update(managed.Address, func(terminal *Terminal) { terminal.Status = nil })
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	if got := await(t, listings); got[0].Status != nil {
		t.Fatalf("cleared listing: %+v", got)
	}
	fake.Emit("event", map[string]any{"type": "status", "terminal": "work/t7"})
	fake.Emit("event", map[string]any{"type": "size", "terminal": managed.Address})
	fake.Emit("event", map[string]any{"type": "foreground", "terminal": managed.Address})
	fake.Emit("heartbeat", map[string]any{"seq": 2})
	select {
	case got := <-listings:
		t.Fatalf("unexpected listing after ignored notifications: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	fake.Emit("missed", map[string]any{"seq": 3})
	await(t, listings)
	cancel()
	if err := await(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want context canceled", err)
	}
}

func TestWatchCoalescesChanges(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	notifications := make(chan struct{}, 64)
	client.onNotification = func() { notifications <- struct{}{} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listed, release := make(chan int, 4), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		calls := 0
		done <- client.Watch(ctx, false, false, func([]Terminal) error {
			calls++
			listed <- calls
			if calls == 2 {
				<-release
			}
			return nil
		})
	}()
	await(t, listed)
	fake.Emit("event", map[string]any{"terminal": managed.Address})
	await(t, notifications)
	await(t, listed)
	for range 50 {
		fake.Emit("event", map[string]any{"terminal": managed.Address})
	}
	for range 50 {
		await(t, notifications)
	}
	close(release)
	await(t, listed)
	cancel()
	if err := await(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want context canceled", err)
	}
	if got := fake.Calls("terminal.list"); got != 3 {
		t.Fatalf("terminal.list calls = %d, want 3", got)
	}
}

func TestWatchEndsWhenCoreGoes(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	listed := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error {
			listed <- struct{}{}
			return nil
		})
	}()
	await(t, listed)
	fake.Stop()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want Core disconnect", err)
	}
}

func TestWatchUnblocksBlockedRelistWhenEventsDisconnect(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	secondListStarted := make(chan struct{})
	unblockList := make(chan struct{})
	defer close(unblockList)
	fake.BeforeList(func(call int) {
		if call == 2 {
			close(secondListStarted)
			<-unblockList
		}
	})
	listed := make(chan struct{}, 2)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error {
			listed <- struct{}{}
			return nil
		})
	}()
	await(t, listed)
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	await(t, secondListStarted)
	// Drop only the event stream while the second terminal.list is still blocked.
	fake.CloseSubscribers()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want event-stream disconnect", err)
	}
}

func TestWatchUnblocksSecondConnectWhenEventsDisconnect(t *testing.T) {
	fake := StartFakeCore(t)
	secondDialStarted := make(chan struct{})
	connects := 0
	client := &Client{
		connect: func(ctx context.Context, _ []string) (*hc.Client, error) {
			connects++
			if connects == 2 {
				close(secondDialStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return hc.Dial(ctx, fake.Socket())
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error { return nil })
	}()
	await(t, secondDialStarted)
	fake.CloseSubscribers()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want event-stream disconnect", err)
	}
}

func TestWatchReturnsListErrorWhileEventsStayOpen(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Fail("terminal.list", &RPCError{Message: "list boom", Kind: "internal"})
	connects := 0
	client := &Client{
		connect: func(ctx context.Context, _ []string) (*hc.Client, error) {
			connects++
			waitForCancel := connects == 2
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return hc.NewClient(ctx, connection, connection, func() error {
				if waitForCancel {
					// Model hc connect blocking Wait until watchCtx cancels it.
					<-ctx.Done()
				}
				stop()
				return connection.Close()
			})
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error { return nil })
	}()
	if err := await(t, done); err == nil || !strings.Contains(err.Error(), "list boom") {
		t.Fatalf("Watch error = %v, want list boom", err)
	}
}

func TestRunLaunchesCommandThroughCredentialHelper(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	terminal, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo with spaces", Identifier: "auth", Context: "build", Command: "npm run dev", ProtectedNames: []string{"CUSTOM_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo", Identifier: "auth", Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Address == second.Address || terminal.Identifier() != "auth" || second.Identifier() != "auth" || fake.Calls("terminal.list") != 0 {
		t.Fatalf("duplicate launches: %+v, %+v; lists: %d", terminal, second, fake.Calls("terminal.list"))
	}
	stored := fake.Terminals()
	if len(stored) != 2 || stored[0].Address != terminal.Address || stored[1].Address != second.Address {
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
		"status_ms": 123, "reported": true,
		"status": {"state": "blocked", "kind": "permission", "msg": "Allow access?", "title": "Permission required", "progress": 75},
		"records": {"kwt": {"state": "working", "app": "claude", "kind": null, "progress": 0, "msg": "a\tb\n\u001b[31m"}}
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
	encoded, err := json.Marshal(terminal)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"status_ms":123`, `"reported":true`, `"progress":75`, `"progress":0`, `"msg":"a\tb\n\u001b[31m"`} {
		if !strings.Contains(string(encoded), field) {
			t.Errorf("missing %s in %s", field, encoded)
		}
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
	if !slices.Equal(fake.ListAllArgs(), []bool{false, true, false}) {
		t.Fatalf("terminal.list all flags = %v, want [false true false]", fake.ListAllArgs())
	}
}

func TestResolveCoreAddresses(t *testing.T) {
	for _, address := range []string{"t7", "t1b", "t25m1", "t9z"} {
		terminals := []Terminal{{Address: "t42", Labels: map[string]string{labelIdentifier: "build-" + address + "0"}}}
		if got, err := Resolve(terminals, address, false); got != nil || err == nil || err.Error() != fmt.Sprintf("no matching Core terminal at %q; use --pattern to search labels and names", address) {
			t.Errorf("stale address %q: %+v, %v", address, got, err)
		}
		terminals = append(terminals, Terminal{Address: address})
		if got, err := Resolve(terminals, address, false); err != nil || got.Address != address {
			t.Errorf("exact address %q: %+v, %v", address, got, err)
		}
	}
	for _, text := range []string{"test", "t007", "t1a", "t2l", "t7-dev"} {
		if got, err := Resolve([]Terminal{{Address: "t42", Name: "my-" + text}}, text, false); err != nil || got.Address != "t42" {
			t.Errorf("ordinary pattern %q: %+v, %v", text, got, err)
		}
	}
}

func TestAttachRefusesProtectedWorkspace(t *testing.T) {
	fake := StartFakeCore(t)
	terminal := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}})
	client, attached := standaloneClient(t, fake)
	if err := client.Attach(t.Context(), terminal.Address); err == nil || len(*attached) != 0 {
		t.Fatalf("attached to protected workspace: %v %v", err, *attached)
	}
}

func TestAttachRefusesMissingAddress(t *testing.T) {
	fake := StartFakeCore(t)
	client, attached := standaloneClient(t, fake)
	err := client.Attach(t.Context(), "t7")
	if err == nil || !strings.Contains(err.Error(), `no matching Core terminal at "t7"; use --pattern to search labels and names`) || !hc.IsKind(err, "not_found") {
		t.Fatalf("missing address error = %v", err)
	}
	if len(*attached) != 0 || fake.Calls("terminal.get") != 1 {
		t.Fatalf("missing address attached = %v; terminal.get calls = %d", *attached, fake.Calls("terminal.get"))
	}
	fake.Fail("terminal.get", &RPCError{Kind: "unavailable", Message: "unavailable"})
	err = client.Attach(t.Context(), "t7")
	if !hc.IsKind(err, "unavailable") || strings.Contains(err.Error(), "--pattern") || len(*attached) != 0 {
		t.Errorf("attach while Core is unavailable = %v, attached %v", err, *attached)
	}
}

func TestResolveExactAddressWinsAndAmbiguityFails(t *testing.T) {
	terminals := []Terminal{{Address: "t1", Labels: map[string]string{labelIdentifier: "auth"}}, {Address: "t2", Labels: map[string]string{labelIdentifier: "auth-tests"}}}
	got, err := Resolve(terminals, "t1", false)
	if err != nil || got.Address != "t1" {
		t.Fatal(got, err)
	}
	for _, patternOnly := range []bool{false, true} {
		if _, err := Resolve(terminals, "aut", patternOnly); err == nil || !strings.HasPrefix(err.Error(), "multiple Core terminals match") {
			t.Errorf("ambiguous pattern (patternOnly=%t): %v", patternOnly, err)
		}
	}
	live, finished, pending := Terminal{Name: "dev", State: "live"}, Terminal{Name: "dev", State: "finished"}, Terminal{Name: "dev", State: "finished", Reason: "spawn_pending"}
	for _, tc := range []struct {
		name    string
		matches []Terminal
		want    string
	}{
		{"only one live", []Terminal{finished, live, finished}, "t2"},
		{"two live", []Terminal{live, finished, live}, ""},
		{"pending may still start", []Terminal{live, pending}, ""},
		{"none live", []Terminal{finished, finished}, ""},
		{"exact finished over partial live", []Terminal{finished, {Name: "dev-server", State: "live"}}, "t1"},
		{"live context beside partial finished", []Terminal{{Name: "web", State: "live", Labels: map[string]string{labelContext: "dev"}}, {Name: "dev-server", State: "finished"}}, ""},
		{"exact name over shared context", []Terminal{finished, {Name: "web", State: "live", Labels: map[string]string{labelContext: "dev"}}}, "t1"},
	} {
		for i := range tc.matches {
			tc.matches[i].Address = fmt.Sprintf("t%d", i+1)
		}
		got, err := Resolve(tc.matches, "dev", false)
		if (err == nil) != (tc.want != "") || (err == nil && got.Address != tc.want) {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
	}
	if got, err := Resolve(terminals, "TESTS", false); err != nil || got.Address != "t2" {
		t.Fatalf("case-insensitive match: %v %v", got, err)
	}
	if _, err := Resolve(terminals, "missing", false); err == nil {
		t.Fatal("unmatched pattern resolved")
	}
}

func TestPendingLaunch(t *testing.T) {
	for _, next := range []string{"live", "exited"} {
		t.Run(next, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true", labelIdentifier: "build"}})
			client, attached := standaloneClient(t, fake)
			list, err := client.List(t.Context(), false, false)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := Resolve(list, "build", false)
			if err != nil {
				t.Fatal(err)
			}
			fake.Update(terminal.Address, func(t *Terminal) { t.State, t.Reason = "finished", "spawn_pending" })
			for _, action := range []func(context.Context, string) error{client.Attach, client.Kill} {
				err := action(t.Context(), selected.Address)
				if err == nil || !strings.Contains(err.Error(), "pending") || !strings.Contains(err.Error(), "hc get t7") || strings.Contains(err.Error(), "finished") {
					t.Errorf("pending launch: %v", err)
				}
			}
			if len(*attached) != 0 || fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 || fake.Calls("terminal.run") != 0 {
				t.Fatal("acted on pending terminal")
			}
			if next == "live" {
				fake.Update(terminal.Address, func(t *Terminal) { t.State, t.Reason = "live", "" })
				if err := client.Attach(t.Context(), terminal.Address); err != nil || !slices.Equal(*attached, []string{"t7"}) {
					t.Fatalf("live attach: %v %v", err, *attached)
				}
			} else {
				fake.Finish(terminal.Address)
				if err := client.Attach(t.Context(), terminal.Address); err == nil || !strings.Contains(err.Error(), "finished") || len(*attached) != 0 {
					t.Fatalf("finished attach: %v %v", err, *attached)
				}
			}
			if err := client.Kill(t.Context(), terminal.Address); err != nil {
				t.Fatal(err)
			}
			wantStops := 0
			if next == "live" {
				wantStops = 1
			}
			if fake.Calls("terminal.kill") != wantStops || fake.Calls("terminal.rm") != 1 || len(fake.Terminals()) != 0 {
				t.Fatalf("stops %d removals %d", fake.Calls("terminal.kill"), fake.Calls("terminal.rm"))
			}
		})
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

func TestActionsRefuseTerminalThatLostManagement(t *testing.T) {
	for _, action := range []string{"attach", "rename", "kill"} {
		t.Run(action, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
			client, attached := standaloneClient(t, fake)
			terminals, err := client.List(t.Context(), false, false)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := Resolve(terminals, terminal.Address, false)
			if err != nil || selected.Address != terminal.Address {
				t.Fatalf("select terminal: %v, %v", selected, err)
			}
			fake.Update(terminal.Address, func(terminal *Terminal) { delete(terminal.Labels, labelManaged) })
			switch action {
			case "attach":
				err = client.Attach(t.Context(), selected.Address)
			case "rename":
				_, err = client.Rename(t.Context(), selected.Address, "new")
			case "kill":
				err = client.Kill(t.Context(), selected.Address)
			}
			if err == nil || !strings.Contains(err.Error(), "not a kwt-managed terminal") {
				t.Fatalf("%s error = %v, want unmanaged refusal", action, err)
			}
			if len(*attached) != 0 {
				t.Fatalf("unexpected attaches: %v", *attached)
			}
			for _, method := range []string{"terminal.label", "terminal.kill", "terminal.rm"} {
				if calls := fake.Calls(method); calls != 0 {
					t.Errorf("%s calls = %d, want 0", method, calls)
				}
			}
		})
	}
}

func TestRenameSetsIdentifierLabel(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true", labelIdentifier: "build"}})
	client, _ := standaloneClient(t, fake)
	renamed, err := client.Rename(t.Context(), managed.Address, "api")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Identifier() != "api" {
		t.Fatalf("rename reply identifier = %q, want api", renamed.Identifier())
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
			_, err := client.Rename(t.Context(), terminal.Address, tc.value)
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

func TestMutationOutcome(t *testing.T) {
	for _, tc := range []struct {
		method, state string
		drop, stopped bool
	}{
		{"terminal.run", "", false, false}, {"terminal.run", "", true, false},
		{"terminal.label", "live", false, false}, {"terminal.label", "live", true, false},
		{"terminal.kill", "live", false, false}, {"terminal.kill", "live", true, false},
		{"terminal.rm", "live", false, true}, {"terminal.rm", "live", true, true},
		{"terminal.rm", "finished", false, false},
	} {
		t.Run(fmt.Sprintf("%s/%s/drop=%t", tc.method, tc.state, tc.drop), func(t *testing.T) {
			fake := StartFakeCore(t)
			client, _ := standaloneClient(t, fake)
			if tc.method != "terminal.run" {
				fake.Add(Terminal{Address: "t1", State: tc.state, Labels: map[string]string{labelManaged: "true"}})
			}
			if tc.drop {
				fake.DropReply(tc.method)
			} else {
				fake.Fail(tc.method, &RPCError{Kind: "refused", Message: "refused"})
			}
			var err error
			switch tc.method {
			case "terminal.run":
				_, err = client.Run(t.Context(), RunOptions{Executable: "kwt", Directory: "/repo", Command: "true"})
			case "terminal.label":
				_, err = client.Rename(t.Context(), "t1", "changed")
			default:
				err = client.Kill(t.Context(), "t1")
			}
			if err == nil || errors.Is(err, ErrOutcomeUncertain) != tc.drop || errors.Is(err, ErrTerminalStopped) != tc.stopped || (!tc.drop && !hc.IsKind(err, "refused")) {
				t.Fatalf("unexpected mutation error: %v", err)
			}
			if got := fake.Calls(tc.method); got != 1 {
				t.Fatalf("%s called %d times, want once", tc.method, got)
			}
			if !tc.drop {
				return
			}
			records := fake.Terminals()
			switch tc.method {
			case "terminal.run":
				if len(records) != 1 {
					t.Fatalf("launch: %+v", records)
				}
			case "terminal.label":
				if records[0].Identifier() != "changed" {
					t.Fatalf("rename: %+v", records)
				}
			case "terminal.kill":
				if !records[0].Finished() {
					t.Fatalf("kill: %+v", records)
				}
			case "terminal.rm":
				if len(records) != 0 {
					t.Fatalf("remove: %+v", records)
				}
			}
		})
	}
}

type cancelOnKillWriter struct {
	strings.Builder
	cancel context.CancelFunc
}

func (w *cancelOnKillWriter) Write(p []byte) (int, error) {
	n, err := w.Builder.Write(p)
	if strings.Contains(string(p), "terminal.kill") {
		w.cancel()
	}
	return n, err
}

func TestMutationCancelBeforeRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	replies := `{"id":1,"result":{"generation":1}}` + "\n" +
		`{"id":2,"result":{"address":"t1","state":"live","labels":{"kwt.managed":"true"}}}` + "\n" +
		`{"id":3,"result":{}}` + "\n"
	sent := &cancelOnKillWriter{cancel: cancel}
	client := &Client{connect: func(ctx context.Context, _ []string) (*hc.Client, error) {
		return hc.NewClient(ctx, strings.NewReader(replies), sent, func() error { return nil })
	}}
	err := client.Kill(ctx, "t1")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrTerminalStopped) || errors.Is(err, ErrOutcomeUncertain) {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(sent.String(), "terminal.rm") {
		t.Fatalf("remove dispatched: %s", sent.String())
	}
}
