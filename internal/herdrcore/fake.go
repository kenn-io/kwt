package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
)

// TestingT is the part of testing.TB FakeCore needs.
type TestingT interface {
	Context() context.Context
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
	Skip(args ...any)
}

// FakeCore is an in-memory Herdr Core for kwt's tests. It serves the RPC
// methods kwt uses on a Unix socket, with Core's naming and removal rules.
type FakeCore struct {
	mu                sync.Mutex
	socket            string
	listener          net.Listener
	terminals         []Terminal
	machines          []map[string]string
	next              int
	calls             map[string]int
	listAllArgs       []bool
	failures          map[string]*RPCError
	dropReply         string
	sent              []string
	subs              map[net.Conn]struct{}
	beforeList        func(call int)
	beforeMachineList func(call int)
	wg                sync.WaitGroup
}

// StartFakeCore serves a fake Core until the test ends. The socket lives in a
// short temporary directory so it fits Unix socket path limits.
func StartFakeCore(t TestingT) *FakeCore {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Herdr Core workspaces use Unix sockets")
	}
	dir, err := os.MkdirTemp("", "kc")
	if err != nil {
		t.Fatalf("fake Core directory: %v", err)
	}
	f := &FakeCore{socket: filepath.Join(dir, "core.sock"), calls: map[string]int{}, failures: map[string]*RPCError{}, subs: map[net.Conn]struct{}{}}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", f.socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("fake Core listener: %v", err)
	}
	f.listener = listener
	f.wg.Go(f.accept)
	t.Cleanup(func() {
		f.Stop()
		_ = os.RemoveAll(dir)
	})
	return f
}

// Socket is the path kwt dials.
func (f *FakeCore) Socket() string { return f.socket }

// Stop closes the socket, as when Core is not running.
func (f *FakeCore) Stop() {
	_ = f.listener.Close()
	f.mu.Lock()
	for connection := range f.subs {
		_ = connection.Close()
	}
	f.mu.Unlock()
	f.wg.Wait()
}

// CloseSubscribers closes every active event-subscription connection without
// closing non-subscriber connections.
func (f *FakeCore) CloseSubscribers() {
	f.mu.Lock()
	for connection := range f.subs {
		_ = connection.Close()
	}
	f.mu.Unlock()
}

// BeforeList installs a hook called outside FakeCore's lock before each
// terminal.list reply. Pass nil to clear it.
func (f *FakeCore) BeforeList(hook func(call int)) {
	f.mu.Lock()
	f.beforeList = hook
	f.mu.Unlock()
}

// BeforeMachineList installs a hook before each machine.list reply.
func (f *FakeCore) BeforeMachineList(hook func(call int)) {
	f.mu.Lock()
	f.beforeMachineList = hook
	f.mu.Unlock()
}

// Emit sends a Core notification to every active events subscription. A
// subscribed connection carries only notifications, as in Core's plain mode.
func (f *FakeCore) Emit(method string, params any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for connection := range f.subs {
		_ = json.NewEncoder(connection).Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}
}

// Add stores a terminal, assigning an address and creation time when absent.
func (f *FakeCore) Add(t Terminal) Terminal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(t)
}

func (f *FakeCore) add(t Terminal) Terminal {
	f.next++
	if t.Address == "" {
		t.Address = fmt.Sprintf("t%d", f.next)
	}
	if t.CreatedMS == 0 {
		t.CreatedMS = int64(1000 + f.next)
	}
	if t.State == "" {
		t.State = "live"
	}
	t.Labels = maps.Clone(t.Labels)
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	f.terminals = append(f.terminals, t)
	return t
}

// Terminals returns a copy of every stored terminal.
func (f *FakeCore) Terminals() []Terminal {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.terminals)
	for i := range out {
		out[i].Labels = maps.Clone(out[i].Labels)
	}
	return out
}

// Update changes a stored terminal in place.
func (f *FakeCore) Update(address string, change func(*Terminal)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.find(address); t != nil {
		change(t)
	}
}

// Finish marks a terminal as exited.
func (f *FakeCore) Finish(address string) {
	f.Update(address, func(t *Terminal) { t.State, t.Reason = "finished", "exited" })
}

// Fail makes every later call to method return failure; nil clears it.
func (f *FakeCore) Fail(method string, failure *RPCError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if failure == nil {
		delete(f.failures, method)
		return
	}
	f.failures[method] = failure
}

// DropReply disconnects after handling method, before sending its reply.
func (f *FakeCore) DropReply(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropReply = method
}

// Calls counts requests for method.
func (f *FakeCore) Calls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// ListAllArgs returns the "all" flag sent with each terminal.list call.
func (f *FakeCore) ListAllArgs() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.listAllArgs)
}

// Sent returns the text of every terminal.send.
func (f *FakeCore) Sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func (f *FakeCore) find(address string) *Terminal {
	for i := range f.terminals {
		if f.terminals[i].Address == address {
			return &f.terminals[i]
		}
	}
	return nil
}

func (f *FakeCore) accept() {
	for {
		connection, err := f.listener.Accept()
		if err != nil {
			return
		}
		f.wg.Go(func() { f.serve(connection) })
	}
}

func (f *FakeCore) serve(connection net.Conn) {
	defer func() { _ = connection.Close() }()
	scanner := bufio.NewScanner(connection)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	encoder := json.NewEncoder(connection)
	defer func() {
		f.mu.Lock()
		delete(f.subs, connection)
		f.mu.Unlock()
	}()
	for scanner.Scan() {
		var request struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			return
		}
		result, failure := f.handle(request.Method, request.Params)
		f.mu.Lock()
		drop := f.dropReply == request.Method
		f.mu.Unlock()
		if drop {
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		if failure != nil {
			reply["error"] = map[string]any{"code": -32000, "message": failure.Message, "data": map[string]string{"kind": failure.Kind, "hint": failure.Hint}}
		} else {
			reply["result"] = result
		}
		if request.Method == "events.subscribe" && failure == nil {
			f.mu.Lock()
			err := encoder.Encode(reply)
			if err == nil {
				f.subs[connection] = struct{}{}
			}
			f.mu.Unlock()
			if err != nil {
				return
			}
			continue
		}
		if encoder.Encode(reply) != nil {
			return
		}
	}
}

func (f *FakeCore) handle(method string, raw json.RawMessage) (any, *RPCError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method]++
	if failure := f.failures[method]; failure != nil {
		return nil, failure
	}
	var params struct {
		All      bool              `json:"all"`
		Labels   map[string]string `json:"labels"`
		Terminal string            `json:"terminal"`
		Text     string            `json:"text"`
		Argv     []string          `json:"argv"`
		Cwd      string            `json:"cwd"`
		Name     string            `json:"name"`
		Keep     bool              `json:"keep"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &params) != nil {
		return nil, &RPCError{Message: "invalid params", Kind: "invalid_params"}
	}
	notFound := &RPCError{Message: fmt.Sprintf("no terminal %q", params.Terminal), Kind: "not_found"}
	switch method {
	case "hello":
		return map[string]any{"generation": protocolGeneration, "framed": false, "core": map[string]string{"id": "fake"}}, nil
	case "events.subscribe":
		if len(params.Labels) > 0 {
			return nil, &RPCError{Message: "events.subscribe does not accept labels", Kind: "invalid_params"}
		}
		return map[string]any{"seq": 0, "terminals": []Terminal{}}, nil
	case "machine.list":
		if hook := f.beforeMachineList; hook != nil {
			call := f.calls[method]
			f.mu.Unlock()
			hook(call)
			f.mu.Lock()
		}
		return map[string]any{"machines": f.machines}, nil
	case "terminal.list":
		call := f.calls[method]
		hook := f.beforeList
		if hook != nil {
			f.mu.Unlock()
			hook(call)
			f.mu.Lock()
		}
		f.listAllArgs = append(f.listAllArgs, params.All)
		terminals := []Terminal{}
		for _, t := range f.terminals {
			if (params.All || t.State == "live") && labelsMatch(t.Labels, params.Labels) {
				terminals = append(terminals, t)
			}
		}
		return map[string]any{"terminals": terminals, "hidden_finished": 0, "machines": []any{}}, nil
	case "terminal.get":
		if t := f.find(params.Terminal); t != nil {
			return *t, nil
		}
		return nil, notFound
	case "terminal.run":
		if params.Name != "" && slices.ContainsFunc(f.terminals, func(t Terminal) bool { return t.Name == params.Name && t.State == "live" }) {
			return nil, &RPCError{Message: fmt.Sprintf("a live terminal is already named %q", params.Name), Kind: "name_taken"}
		}
		return f.add(Terminal{Name: params.Name, Labels: params.Labels, Argv: params.Argv, Directory: params.Cwd, Keep: params.Keep}), nil
	case "terminal.send":
		if f.find(params.Terminal) == nil {
			return nil, notFound
		}
		f.sent = append(f.sent, params.Text)
		return map[string]any{"turn": 0}, nil
	case "terminal.label":
		t := f.find(params.Terminal)
		if t == nil {
			return nil, notFound
		}
		for key, value := range params.Labels {
			if value == "" {
				delete(t.Labels, key)
			} else {
				t.Labels[key] = value
			}
		}
		return *t, nil
	case "terminal.kill":
		t := f.find(params.Terminal)
		if t == nil {
			return nil, notFound
		}
		t.State, t.Reason = "finished", "killed"
		return *t, nil
	case "terminal.rm":
		t := f.find(params.Terminal)
		if t == nil {
			return nil, notFound
		}
		if t.State == "live" {
			return nil, &RPCError{Message: t.Address + " is still running", Kind: "live"}
		}
		f.terminals = slices.DeleteFunc(f.terminals, func(other Terminal) bool { return other.Address == params.Terminal })
		return map[string]string{"removed": params.Terminal}, nil
	}
	return nil, &RPCError{Message: "unknown method " + method, Kind: "method_not_found"}
}

func labelsMatch(labels, want map[string]string) bool {
	for key, value := range want {
		if labels[key] != value {
			return false
		}
	}
	return true
}
