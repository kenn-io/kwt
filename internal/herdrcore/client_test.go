package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		done <- client.Watch(ctx, ListOptions{}, func(terminals []Terminal) error {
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
	if fake.Calls("machine.list") != 0 {
		t.Error("local watch checked machines")
	}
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
		done <- client.Watch(ctx, ListOptions{}, func([]Terminal) error {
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
		done <- client.Watch(t.Context(), ListOptions{}, func([]Terminal) error {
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
	fake.BeforeCall("terminal.list", func(call int) {
		if call == 2 {
			close(secondListStarted)
			<-unblockList
		}
	})
	listed := make(chan struct{}, 2)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), ListOptions{}, func([]Terminal) error {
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
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connects++
			if connects == 2 {
				close(secondDialStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			}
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
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), ListOptions{}, func([]Terminal) error { return nil })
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
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connects++
			waitForCancel := connects == 2
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return newSession(ctx, connection, connection, func() error {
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
		done <- client.Watch(t.Context(), ListOptions{}, func([]Terminal) error { return nil })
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

	current, err := client.List(t.Context(), ListOptions{})
	if err != nil || len(current) != 1 || current[0].Address != live.Address {
		t.Fatalf("live list %+v: %v", current, err)
	}
	all, err := client.List(t.Context(), ListOptions{All: true})
	if err != nil || len(all) != 2 || all[1].Address != finished.Address {
		t.Fatalf("full list %+v: %v", all, err)
	}
	unmanaged, err := client.List(t.Context(), ListOptions{IncludeUnmanaged: true})
	if err != nil || len(unmanaged) != 2 || unmanaged[1].Address != "t3" {
		t.Fatalf("unmanaged list %+v: %v", unmanaged, err)
	}
	if !slices.Equal(fake.ListAllArgs(), []bool{false, true, false}) {
		t.Fatalf("terminal.list all flags = %v, want [false true false]", fake.ListAllArgs())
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

func TestResolveQualifiedAddressDoesNotMatchLocalIdentifier(t *testing.T) {
	terminals := []Terminal{{Address: "t1", Labels: map[string]string{labelIdentifier: "build devbox/t7"}}}
	if got, err := Resolve(terminals, "devbox/t7"); err == nil {
		t.Errorf("qualified address resolved to local terminal: %+v", got)
	}
	for _, label := range []string{"feature/test", "feature/team"} {
		terminals[0].Labels[labelIdentifier] = label
		if got, err := Resolve(terminals, label); err != nil || got.Address != "t1" {
			t.Errorf("ordinary label %q: %+v, %v", label, got, err)
		}
	}
	if got, err := Resolve(terminals, "t1"); err != nil || got.Address != "t1" {
		t.Errorf("local address: %+v, %v", got, err)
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
			if err == nil || errors.Is(err, ErrOutcomeUncertain) != tc.drop || errors.Is(err, ErrTerminalStopped) != tc.stopped || (!tc.drop && !IsKind(err, "refused")) {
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

func TestMutationReplyBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, method, reply                string
		cancel, uncertain, result, success bool
	}{
		{"before dispatch", "terminal.label", "", true, false, false, false},
		{"read failure", "terminal.get", "", false, false, false, false},
		{"mismatched refusal", "terminal.label", `{"id":2,"error":{"message":"no"}}`, false, true, false, false},
		{"missing result", "terminal.kill", `{"id":1}`, false, true, false, false},
		{"list missing result", "terminal.list", `{"id":1}`, false, false, true, false},
		{"get missing result", "terminal.get", `{"id":1}`, false, false, true, false},
		{"subscription missing result", "events.subscribe", `{"id":1}`, false, false, false, true},
		{"malformed reply", "terminal.rm", `{`, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			var sent strings.Builder
			s := &session{scanner: bufio.NewScanner(strings.NewReader(tc.reply)), writer: &sent}
			var result any
			var target any
			if tc.result {
				target = &result
			}
			err := s.call(ctx, tc.method, nil, target)
			if (err == nil) != tc.success || errors.Is(err, ErrOutcomeUncertain) != tc.uncertain {
				t.Fatalf("call error: %v, want uncertain=%v", err, tc.uncertain)
			}
			if tc.cancel && (!errors.Is(err, context.Canceled) || sent.Len() != 0) {
				t.Fatalf("canceled call: %q, %v", sent.String(), err)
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
	replies := `{"id":1,"result":{"address":"t1","state":"live","labels":{"kwt.managed":"true"}}}` + "\n" + `{"id":2,"result":{}}` + "\n"
	sent := &cancelOnKillWriter{cancel: cancel}
	client := &Client{connect: func(context.Context, []string) (*session, error) {
		return &session{scanner: bufio.NewScanner(strings.NewReader(replies)), writer: sent, closer: func() error { return nil }}, nil
	}}
	err := client.Kill(ctx, "t1")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrTerminalStopped) || errors.Is(err, ErrOutcomeUncertain) {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(sent.String(), "terminal.rm") {
		t.Fatalf("remove dispatched: %s", sent.String())
	}
}

func (f *FakeCore) setMachine(name, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines = []map[string]string{{"name": name, "state": state}}
}

func TestListMachine(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	opts := ListOptions{Machine: "devbox"}
	for _, state := range []string{"missing", "connecting", "needs_login", "unreachable"} {
		if state != "missing" {
			fake.setMachine("devbox", state)
		}
		if got, err := client.List(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "devbox") || !strings.Contains(err.Error(), state) || got != nil {
			t.Fatalf("%s: %+v, %v", state, got, err)
		}
	}
	fake.setMachine("devbox", "connected")
	managed := map[string]string{labelManaged: "true"}
	for _, address := range []string{"t7", "devbox/t7", "devbox2/t7", "/t7", "devbox/", "devbox/-bad", "devbox/t7/t8"} {
		fake.Add(Terminal{Address: address, Labels: managed})
	}
	fake.Add(Terminal{Address: "devbox/t8", Labels: managed, State: "finished"})
	fake.Add(Terminal{Address: "devbox/t9"})
	got, err := client.List(t.Context(), opts)
	if err != nil || len(got) != 1 || got[0].Address != "devbox/t7" {
		t.Fatalf("managed live: %+v, %v", got, err)
	}
	opts.All, opts.IncludeUnmanaged = true, true
	got, err = client.List(t.Context(), opts)
	if err != nil || len(got) != 3 || got[1].Address != "devbox/t8" || got[2].Address != "devbox/t9" {
		t.Fatalf("all: %+v, %v", got, err)
	}
}

func TestListMachineRejectsDisconnectedSnapshot(t *testing.T) {
	fake := StartFakeCore(t)
	fake.setMachine("devbox", "connecting")
	fake.BeforeCall("machine.list", func(int) { fake.setMachine("devbox", "connected") })
	client, _ := standaloneClient(t, fake)
	got, err := client.List(t.Context(), ListOptions{Machine: "devbox"})
	if err == nil || !strings.Contains(err.Error(), "devbox") || !strings.Contains(err.Error(), "connecting") || got != nil {
		t.Fatalf("connecting snapshot: %+v, %v", got, err)
	}
}

func TestWatchMachine(t *testing.T) {
	fake := StartFakeCore(t)
	fake.setMachine("devbox", "connected")
	client, _ := standaloneClient(t, fake)
	connect := client.connect
	closed := 0
	client.connect = func(ctx context.Context, env []string) (*session, error) {
		s, err := connect(ctx, env)
		if err == nil {
			closeSession := s.closer
			s.closer = func() error { closed++; return closeSession() }
		}
		return s, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listings := make(chan []Terminal, 5)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, ListOptions{Machine: "devbox"}, func(rows []Terminal) error {
			listings <- rows
			return nil
		})
	}()
	if got := await(t, listings); got == nil || len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
	fake.setMachine("devbox", "unreachable")
	fake.Emit("heartbeat", map[string]any{"seq": 1})
	if err := await(t, done); err == nil || !strings.Contains(err.Error(), "devbox") || !strings.Contains(err.Error(), "unreachable") || closed != 2 || len(listings) != 0 {
		t.Fatalf("disconnect: err=%v closed=%d extra snapshots=%d", err, closed, len(listings))
	}
}

func TestWatchMachineHeartbeatEventsDisconnect(t *testing.T) {
	fake := StartFakeCore(t)
	fake.setMachine("devbox", "connected")
	client, _ := standaloneClient(t, fake)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	fake.BeforeCall("machine.list", func(call int) {
		if call == 2 {
			close(started)
			<-release
		}
	})
	listed, done := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), ListOptions{Machine: "devbox"}, func([]Terminal) error {
			listed <- struct{}{}
			return nil
		})
	}()
	await(t, listed)
	fake.Emit("heartbeat", map[string]any{"seq": 1})
	await(t, started)
	fake.CloseSubscribers()
	if err := await(t, done); err == nil || !strings.Contains(err.Error(), "herdr Core events: connection closed") || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want event-stream disconnect", err)
	}
}

func TestWatchMachineIgnoresOtherMachines(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := client.connect(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.closer()
	if err := s.subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	dirty, notifications, done := make(chan struct{}, 1), make(chan struct{}, 1), make(chan error, 1)
	go func() {
		done <- s.changes(ctx, ListOptions{Machine: "devbox"}, dirty, nil, func() { notifications <- struct{}{} })
	}()
	for _, address := range []string{"t7", "devbox2/t7", "devbox/t7/t8"} {
		fake.Emit("event", map[string]any{"terminal": address, "type": "status"})
		await(t, notifications)
		select {
		case <-dirty:
			t.Fatalf("unrelated address %q triggered relist", address)
		default:
		}
	}
	cancel()
	await(t, done)
}

func TestWatchMachineProgressAndResync(t *testing.T) {
	fake := StartFakeCore(t)
	fake.setMachine("devbox", "connected")
	for _, address := range []string{"t7", "devbox/t7", "devbox2/t7"} {
		fake.Add(Terminal{Address: address, Labels: map[string]string{labelManaged: "true"}, Status: &Status{State: "working"}})
	}
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listings := make(chan []Terminal, 5)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, ListOptions{Machine: "devbox"}, func(rows []Terminal) error {
			listings <- rows
			return nil
		})
	}()
	if got := await(t, listings); len(got) != 1 || got[0].Address != "devbox/t7" {
		t.Fatalf("initial: %+v", got)
	}
	for _, address := range []string{"t7", "devbox2/t7", "devbox/t7/t8"} {
		fake.Emit("event", map[string]any{"terminal": address, "type": "status"})
	}
	for i, method := range []string{"event", "missed"} {
		progress := uint8(40 + i)
		fake.Update("devbox/t7", func(row *Terminal) { row.Status.Progress = &progress })
		params := map[string]any{}
		if method == "event" {
			params["terminal"] = "devbox/t7"
			params["type"] = "status"
		}
		fake.Emit(method, params)
		got := await(t, listings)
		if len(got) != 1 || got[0].Address != "devbox/t7" || got[0].Status == nil || got[0].Status.Progress == nil || *got[0].Status.Progress != progress {
			t.Fatalf("%s: %+v", method, got)
		}
	}
	cancel()
	if err := await(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
