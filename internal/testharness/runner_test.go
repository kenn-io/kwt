package testharness

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRequireGitVersion(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		wantErr string
	}{
		{name: "too old", output: "git version 2.31.8", wantErr: "git 2.32 or newer is required; found Git 2.31.8"},
		{name: "minimum", output: "git version 2.32.0"},
		{name: "windows suffix", output: "git version 2.55.0.windows.1"},
		{name: "newer major", output: "git version 3.0.0"},
		{name: "malformed", output: "git unknown", wantErr: "unexpected Git version output"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireGitVersion(tt.output)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("requireGitVersion(%q): %v", tt.output, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("requireGitVersion(%q) error = %v, want containing %q", tt.output, err, tt.wantErr)
			}
		})
	}
}

func TestBootstrapEnvironmentContract(t *testing.T) {
	if os.Getenv("KWT_TEST_BOOTSTRAP") != "1" {
		t.Skip("requires the outer test bootstrap")
	}
	for _, key := range []string{
		"GOPRIVATE", "GONOPROXY", "GONOSUMDB", "MY_TOKEN",
		callerKwtHomeEnvironment,
	} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("%s reached the test process", key)
		}
	}
	for key, want := range map[string]string{
		"GOAUTH":      "off",
		"GOENV":       "off",
		"GOPROXY":     "https://proxy.golang.org",
		"GOSUMDB":     "sum.golang.org",
		"GOTOOLCHAIN": "auto",
		"GOVCS":       "*:off",
	} {
		if got := os.Getenv(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestIsolatedEnvironmentReplacesGitKWTAndProxyState(t *testing.T) {
	scratch := t.TempDir()
	base := []string{
		"HOME=/developer/home",
		"PATH=/developer/bin",
		"GOCACHE=/developer/go-cache",
		"KWT_HOME=/developer/kwt",
		"GIT_DIR=/developer/repository/.git",
		"Git_Config_Global=/developer/global.gitconfig",
		"HTTP_PROXY=http://old-proxy.example",
		"https_proxy=http://old-secure-proxy.example",
		"ALL_PROXY=socks5://old-proxy.example",
		"no_proxy=old-host.example",
	}

	got := isolatedEnvironment(
		base,
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"},
		scratch,
		"127.0.0.1:43123",
	)

	assertEnvironmentValue(t, got, "HOME", "/developer/home")
	assertEnvironmentValue(t, got, "PATH", "/developer/bin")
	assertEnvironmentValue(t, got, "GOCACHE", "/developer/go-cache")
	assertEnvironmentValue(t, got, "KWT_HOME", filepath.Join(scratch, "kwt"))
	assertEnvironmentValue(t, got, "KWT_TEST_HARNESS", filepath.Join(scratch, "kwt"))
	assertEnvironmentValue(t, got, "HOST_PROC", filepath.Join(scratch, "proc"))
	assertEnvironmentValue(t, got, "GIT_CONFIG_GLOBAL", filepath.Join(scratch, "gitconfig"))
	assertEnvironmentValue(t, got, "GIT_CONFIG_NOSYSTEM", "1")
	assertEnvironmentValue(t, got, "GIT_TERMINAL_PROMPT", "0")
	assertEnvironmentValue(t, got, "GIT_ALLOW_PROTOCOL", "file")
	assertEnvironmentValue(t, got, "HTTP_PROXY", "http://127.0.0.1:43123")
	assertEnvironmentValue(t, got, "HTTPS_PROXY", "http://127.0.0.1:43123")
	assertEnvironmentValue(t, got, "ALL_PROXY", "http://127.0.0.1:43123")
	assertEnvironmentValue(t, got, "NO_PROXY", "localhost,127.0.0.1,::1")
	assertEnvironmentMissing(t, got, "GIT_DIR")
	assertUniqueEnvironmentKeys(t, got)
}

func TestPreparationEnvironmentKeepsCallerProxyAndOmitsTransportLimit(t *testing.T) {
	scratch := t.TempDir()
	base := []string{
		"HOME=/developer/home",
		"HTTP_PROXY=http://module-proxy.example",
		"GIT_ALLOW_PROTOCOL=https",
		"GIT_WORK_TREE=/developer/repository",
	}

	got := preparationEnvironment(
		base,
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"},
		scratch,
	)

	assertEnvironmentValue(t, got, "HOME", "/developer/home")
	assertEnvironmentValue(t, got, "HTTP_PROXY", "http://module-proxy.example")
	assertEnvironmentValue(t, got, "KWT_HOME", filepath.Join(scratch, "kwt"))
	assertEnvironmentValue(t, got, "GIT_CONFIG_GLOBAL", filepath.Join(scratch, "gitconfig"))
	assertEnvironmentValue(t, got, "GIT_CONFIG_NOSYSTEM", "1")
	assertEnvironmentValue(t, got, "GIT_TERMINAL_PROMPT", "0")
	assertEnvironmentMissing(t, got, "GIT_ALLOW_PROTOCOL")
	assertEnvironmentMissing(t, got, "GIT_WORK_TREE")
}

func TestProtectedEnvironmentNamesIncludeConfiguredFleetToken(t *testing.T) {
	kwtHome := t.TempDir()
	t.Setenv("KWT_HOME", kwtHome)
	if err := os.WriteFile(
		filepath.Join(kwtHome, "config.toml"),
		[]byte("[fleet]\ntoken_env = 'CUSTOM_FLEET_TOKEN'\n"),
		0o600,
	); err != nil {
		t.Fatalf("write global config: %v", err)
	}

	got, err := protectedEnvironmentNames()
	if err != nil {
		t.Fatalf("protectedEnvironmentNames: %v", err)
	}
	want := "KWT_GITHUB_TOKEN\nKWT_FLEET_TOKEN\nCUSTOM_FLEET_TOKEN"
	if strings.Join(got, "\n") != want {
		t.Fatalf("protected environment names = %q, want %q", got, want)
	}
}

func TestDenyProxyRecordsAndRejectsHTTPAndConnect(t *testing.T) {
	proxy, err := startDenyProxy(t.Context())
	if err != nil {
		t.Fatalf("startDenyProxy: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := proxy.Close(); closeErr != nil {
			t.Errorf("close deny proxy: %v", closeErr)
		}
	})

	proxyURL, err := url.Parse("http://" + proxy.Address())
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://external.example/path", nil)
	if err != nil {
		t.Fatalf("build GET request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET through deny proxy: %v", err)
	}
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET status = %d, want %d", response.StatusCode, http.StatusBadGateway)
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		t.Fatalf("close GET response: %v", closeErr)
	}

	connection, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", proxy.Address())
	if err != nil {
		t.Fatalf("connect to deny proxy: %v", err)
	}
	if _, err = connection.Write([]byte("CONNECT secure.example:443 HTTP/1.1\r\nHost: secure.example:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT request: %v", err)
	}
	connectResponse, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if connectResponse.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT status = %d, want %d", connectResponse.StatusCode, http.StatusBadGateway)
	}
	if closeErr := connectResponse.Body.Close(); closeErr != nil {
		t.Fatalf("close CONNECT response: %v", closeErr)
	}
	if closeErr := connection.Close(); closeErr != nil {
		t.Fatalf("close CONNECT connection: %v", closeErr)
	}

	want := []string{"GET external.example", "CONNECT secure.example:443"}
	got := proxy.Requests()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests = %q, want %q", got, want)
	}
}

func TestRunRejectsGitOlderThan232BeforeGoCommands(t *testing.T) {
	var commands []string
	execute := func(
		_ context.Context,
		_ []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return "git version 2.31.8", nil
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./..."},
		io.Discard,
		&stderr,
		[]string{"HOME=/developer/home"},
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"},
		execute,
	)

	if exitCode == 0 {
		t.Fatal("runWith exit code = 0, want failure")
	}
	if got, want := strings.Join(commands, "\n"), "git version"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "git 2.32 or newer is required") {
		t.Fatalf("stderr = %q, want Git version requirement", stderr.String())
	}
}

func TestRunDoesNotForwardProtectedEnvironment(t *testing.T) {
	protectedNames := []string{
		"KWT_GITHUB_TOKEN",
		"KWT_FLEET_TOKEN",
		"CUSTOM_FLEET_TOKEN",
	}
	var commands []string
	execute := func(
		_ context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		for _, protectedName := range protectedNames {
			assertEnvironmentMissing(t, environment, protectedName)
		}
		command := strings.Join(append([]string{name}, args...), " ")
		commands = append(commands, command)
		if command == "git version" {
			return "git version 2.55.0", nil
		}
		return "", nil
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./internal/example"},
		io.Discard,
		&stderr,
		[]string{
			"HOME=/developer/home",
			"KWT_GITHUB_TOKEN=github-secret",
			"kwt_fleet_token=fleet-secret",
			"Custom_Fleet_Token=custom-secret",
		},
		protectedNames,
		execute,
	)

	if exitCode != 0 {
		t.Fatalf("runWith exit code = %d, stderr = %q", exitCode, stderr.String())
	}
	if got, want := strings.Join(commands, "\n"), "git version\ngo mod download\ngo test ./internal/example"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestRunStartsGotestsumInsideIsolation(t *testing.T) {
	var commands []string
	execute := func(
		_ context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		command := strings.Join(append([]string{name}, args...), " ")
		commands = append(commands, command)
		if command == "git version" {
			return "git version 2.55.0", nil
		}
		if name == "go" && len(args) > 0 && args[0] == "tool" {
			assertEnvironmentMissing(t, environment, "KWT_GITHUB_TOKEN")
			if environmentValue(t, environment, "HTTP_PROXY") == "" {
				t.Fatal("gotestsum started without the outbound deny proxy")
			}
		}
		return "", nil
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{
			"gotestsum", "--jsonfile", "gotestsum/linux.json",
			"--packages", "./internal/example ./internal/other",
			"--", "-run", "^TestExample$",
		},
		io.Discard,
		&stderr,
		[]string{"HOME=/developer/home", "KWT_GITHUB_TOKEN=github-secret"},
		[]string{"KWT_GITHUB_TOKEN"},
		execute,
	)

	if exitCode != 0 {
		t.Fatalf("runWith exit code = %d, stderr = %q", exitCode, stderr.String())
	}
	want := "git version\ngo mod download\n" +
		"go tool gotestsum --jsonfile gotestsum/linux.json " +
		"--packages ./internal/example ./internal/other -- -run ^TestExample$"
	if got := strings.Join(commands, "\n"); got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestRunFailsAfterSuccessfulTestsAttemptOutboundHTTP(t *testing.T) {
	var commands []string
	execute := func(
		ctx context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		command := strings.Join(append([]string{name}, args...), " ")
		commands = append(commands, command)
		switch command {
		case "git version":
			return "git version 2.55.0", nil
		case "go mod download":
			return "", nil
		case "go test ./internal/example":
			proxyValue := environmentValue(t, environment, "HTTP_PROXY")
			proxyURL, err := url.Parse(proxyValue)
			if err != nil {
				return "", err
			}
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://missed-fixture.example/path", nil)
			if err != nil {
				return "", err
			}
			response, err := client.Do(request)
			if err != nil {
				return "", err
			}
			return "", response.Body.Close()
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./internal/example"},
		io.Discard,
		&stderr,
		[]string{"HOME=/developer/home"},
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"},
		execute,
	)

	if exitCode == 0 {
		t.Fatal("runWith exit code = 0, want failure")
	}
	if got, want := strings.Join(commands, "\n"), "git version\ngo mod download\ngo test ./internal/example"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "GET missed-fixture.example") {
		t.Fatalf("stderr = %q, want recorded outbound request", stderr.String())
	}
}

func TestRunFailsWhenTestsUseSharedHarnessKwtHome(t *testing.T) {
	execute := func(
		_ context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		command := strings.Join(append([]string{name}, args...), " ")
		switch command {
		case "git version":
			return "git version 2.55.0", nil
		case "go mod download":
			return "", nil
		case "go test ./internal/example":
			kwtHome := environmentValue(t, environment, "KWT_HOME")
			return "", os.WriteFile(filepath.Join(kwtHome, "registry.json"), []byte("{}"), 0o600)
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./internal/example"},
		io.Discard,
		&stderr,
		[]string{"HOME=/developer/home"},
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"},
		execute,
	)

	if exitCode == 0 {
		t.Fatal("runWith exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "tests used shared harness KWT_HOME") ||
		!strings.Contains(stderr.String(), "registry.json") {
		t.Fatalf("stderr = %q, want shared KWT_HOME failure", stderr.String())
	}
}

func assertEnvironmentValue(t *testing.T, environment []string, key, want string) {
	t.Helper()
	for _, entry := range environment {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			if value != want {
				t.Fatalf("%s = %q, want %q", key, value, want)
			}
			return
		}
	}
	t.Fatalf("%s is missing from environment", key)
}

func environmentValue(t *testing.T, environment []string, key string) string {
	t.Helper()
	for _, entry := range environment {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			return value
		}
	}
	t.Fatalf("%s is missing from environment", key)
	return ""
}

func assertEnvironmentMissing(t *testing.T, environment []string, key string) {
	t.Helper()
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			t.Fatalf("%s unexpectedly remains in environment", key)
		}
	}
}

func assertUniqueEnvironmentKeys(t *testing.T, environment []string) {
	t.Helper()
	seen := make(map[string]struct{}, len(environment))
	for _, entry := range environment {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("invalid environment entry %q", entry)
		}
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if _, ok := seen[key]; ok {
			t.Fatalf("environment key %q appears more than once", key)
		}
		seen[key] = struct{}{}
	}
}

func TestRunKeepsTmuxSocketsInPrivateDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kwt's tests use tmux only on POSIX hosts")
	}
	bin := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(bin, "tmux"),
		[]byte("#!/bin/sh\nprintf '%s' \"$TMUX_TMPDIR\"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	var socketDir string
	execute := func(
		ctx context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		if name == "git" {
			return "git version 2.55.0", nil
		}
		if name != "go" || args[0] != "test" {
			return "", nil
		}
		assertEnvironmentMissing(t, environment, "TMUX")
		// kwt clears TMUX_TMPDIR for its named servers.
		command := exec.CommandContext(ctx, "/bin/sh", "-c", "env -u TMUX_TMPDIR tmux")
		command.Env = environment
		output, err := command.Output()
		if err != nil {
			t.Fatalf("run tmux through the test PATH: %v", err)
		}
		socketDir = string(output)
		if info, err := os.Stat(socketDir); err != nil || !info.IsDir() {
			t.Fatalf("tmux socket directory %q is not a directory: %v", socketDir, err)
		}
		return "", nil
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./internal/example"},
		io.Discard,
		&stderr,
		[]string{"PATH=" + bin + ":/usr/bin:/bin", "TMUX=/tmp/tmux-0/default,1,0"},
		nil,
		execute,
	)

	if exitCode != 0 {
		t.Fatalf("runWith exit code = %d, stderr = %q", exitCode, stderr.String())
	}
	if !strings.HasPrefix(socketDir, "/tmp/kwt-tmux-") {
		t.Fatalf("tmux socket directory = %q, want a private directory under /tmp", socketDir)
	}
	if _, err := os.Stat(socketDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private tmux directory remains after the run: %v", err)
	}
}

func TestRunLeavesPathAloneWithoutTmux(t *testing.T) {
	execute := func(
		_ context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		if name == "git" {
			return "git version 2.55.0", nil
		}
		if name == "go" && args[0] == "test" {
			// Tests that need tmux skip when it is missing.
			assertEnvironmentValue(t, environment, "PATH", "/nonexistent")
			assertEnvironmentMissing(t, environment, "TMUX_TMPDIR")
		}
		return "", nil
	}
	var stderr bytes.Buffer

	exitCode := runWith(
		t.Context(),
		[]string{"./internal/example"},
		io.Discard,
		&stderr,
		[]string{"PATH=/nonexistent"},
		nil,
		execute,
	)

	if exitCode != 0 {
		t.Fatalf("runWith exit code = %d, stderr = %q", exitCode, stderr.String())
	}
}

// A relative PATH entry names a directory relative to the harness, not to
// each test's package directory, and "." must not make the wrapper run itself.
func TestRunResolvesRelativeTmuxPathEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kwt's tests use tmux only on POSIX hosts")
	}
	for _, entry := range []string{"bin", "."} {
		t.Run(entry, func(t *testing.T) {
			harnessDir := t.TempDir()
			t.Chdir(harnessDir)
			if err := os.MkdirAll(filepath.Join(harnessDir, entry), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(
				filepath.Join(harnessDir, entry, "tmux"),
				[]byte("#!/bin/sh\nprintf 'real tmux'\n"),
				0o700,
			); err != nil {
				t.Fatal(err)
			}
			var output string
			execute := func(
				ctx context.Context,
				environment []string,
				_, _ io.Writer,
				name string,
				args ...string,
			) (string, error) {
				if name == "git" {
					return "git version 2.55.0", nil
				}
				if name != "go" || args[0] != "test" {
					return "", nil
				}
				// Tests run tmux from their own package directory.
				command := exec.CommandContext(ctx, "/bin/sh", "-c", "env -u TMUX_TMPDIR tmux")
				command.Dir = t.TempDir()
				command.Env = environment
				result, err := command.CombinedOutput()
				if err != nil {
					t.Errorf("run tmux from another directory: %v: %s", err, result)
				}
				output = string(result)
				return "", nil
			}
			var stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			exitCode := runWith(
				ctx,
				[]string{"./internal/example"},
				io.Discard,
				&stderr,
				[]string{"PATH=" + entry + ":/usr/bin:/bin"},
				nil,
				execute,
			)

			if exitCode != 0 {
				t.Fatalf("runWith exit code = %d, stderr = %q", exitCode, stderr.String())
			}
			if output != "real tmux" {
				t.Fatalf("tmux output = %q, want the real tmux", output)
			}
		})
	}
}

// Interrupting a run cancels its context. Detached tmux servers do not get
// the terminal's signal, so the harness must still stop them and remove the
// private directory.
func TestRunStopsTmuxServersWhenCanceled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kwt's tests use tmux only on POSIX hosts")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not found in PATH")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var serverPID int
	var socketDir string
	execute := func(
		ctx context.Context,
		environment []string,
		_, _ io.Writer,
		name string,
		args ...string,
	) (string, error) {
		if name == "git" {
			return "git version 2.55.0", nil
		}
		if name != "go" || args[0] != "test" {
			return "", nil
		}
		socketDir = environmentValue(t, environment, "TMUX_TMPDIR")
		command := exec.CommandContext(ctx, "/bin/sh", "-c",
			"env -u TMUX_TMPDIR tmux -f /dev/null -L kwt-canceltest new-session -d -P -F '#{pid}' 'sleep 60'")
		command.Env = environment
		output, err := command.CombinedOutput()
		if err != nil {
			t.Errorf("start detached tmux server: %v: %s", err, output)
			return "", err
		}
		serverPID, err = strconv.Atoi(strings.TrimSpace(string(output)))
		if err != nil {
			t.Errorf("parse tmux server pid %q: %v", output, err)
		}
		cancel()
		return "", ctx.Err()
	}
	var stderr bytes.Buffer

	exitCode := runWith(ctx, []string{"./internal/example"}, io.Discard, &stderr,
		[]string{"PATH=" + os.Getenv("PATH")}, nil, execute)

	if exitCode == 0 {
		t.Fatal("canceled run reported success")
	}
	if serverPID == 0 {
		t.Fatal("tmux server did not start")
	}
	if !strings.HasPrefix(socketDir, "/tmp/kwt-tmux-") {
		t.Fatalf("tmux socket directory = %q, want a private directory under /tmp", socketDir)
	}
	if _, err := os.Stat(filepath.Dir(socketDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private tmux directory remains after a canceled run: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for processExists(serverPID) {
		if time.Now().After(deadline) {
			if process, err := os.FindProcess(serverPID); err == nil {
				_ = process.Kill()
			}
			t.Fatalf("tmux server %d still runs after a canceled run", serverPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func processExists(pid int) bool {
	process, err := os.FindProcess(pid)
	return err == nil && process.Signal(syscall.Signal(0)) == nil
}
