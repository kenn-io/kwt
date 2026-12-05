//go:build unix

package agentstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

type procInfo struct {
	ppid int
	tty  string
	comm string
	name string
	argv []string
}

// validTTYPattern matches a terminal name as ps prints it, such as ttys102
// or pts/3. ps prints "?", "??", or "-" for a process with no terminal.
var validTTYPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9/_-]*$`)

const (
	maxAncestorHops  = 32
	maxWriteAttempts = 8
	// paneLookupBudget bounds the whole walk to the pane's terminal, so a
	// slow process table cannot hold the hook past the agent's timeout.
	paneLookupBudget = time.Second
)

func isCoreServerName(name string) bool {
	return name == "herdr-core" || name == "hc"
}

func validTTYName(tty string) bool {
	if strings.Contains(tty, "..") {
		return false
	}
	return validTTYPattern.MatchString(tty)
}

// resolvePaneTTY walks ancestors from pid to find the controlling TTY of the
// Rex pane or Herdr Core terminal beneath its nearest server process. It
// refuses to return any TTY unless that nearest server matches targets, sits
// strictly above the TTY holder, and every ancestor with a controlling TTY
// below the server shares that single TTY (blocking nested terminals that
// inherited the outer environment). It also rejects hooks spawned beneath
// Codex's shared app-server daemon (which can serve other panes while
// remaining a child of the pane that launched it). An ancestor whose command
// line cannot be read might be that daemon, so it is rejected too. Servers are
// recognized by name alone, because one that runs as another account hides its
// command line.
func resolvePaneTTY(
	ctx context.Context,
	pid int,
	targets paneTargets,
	lookup func(context.Context, int) (procInfo, error),
) (string, bool) {
	if !targets.any() {
		return "", false
	}
	var foundTTY string
	for range maxAncestorHops {
		if pid <= 1 {
			return "", false
		}
		info, err := lookup(ctx, pid)
		if err != nil {
			return "", false
		}
		server := filepath.Base(strings.TrimSpace(info.comm))
		if server == "rex" {
			return foundTTY, targets.rex && foundTTY != ""
		}
		if isCoreServerName(server) {
			return foundTTY, targets.core && foundTTY != ""
		}
		if len(info.argv) == 0 || IsCodexAppServer(info.name, info.argv) {
			return "", false
		}
		if validTTYName(info.tty) {
			ttyPath := "/dev/" + info.tty
			if foundTTY == "" {
				foundTTY = ttyPath
			} else if foundTTY != ttyPath {
				return "", false
			}
		}
		if info.ppid <= 1 || info.ppid == pid {
			return "", false
		}
		pid = info.ppid
	}
	return "", false
}

func parsePSLine(line string) (procInfo, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return procInfo{}, fmt.Errorf("empty ps output")
	}
	ppidStr, rest, ok := cutWhitespace(trimmed)
	if !ok {
		return procInfo{}, fmt.Errorf("malformed ps line %q", trimmed)
	}
	ppid, err := strconv.Atoi(ppidStr)
	if err != nil {
		return procInfo{}, fmt.Errorf("invalid ppid %q: %w", ppidStr, err)
	}
	tty, comm, ok := cutWhitespace(rest)
	if !ok {
		return procInfo{}, fmt.Errorf("malformed ps line %q", trimmed)
	}
	return procInfo{ppid: ppid, tty: tty, comm: strings.TrimSpace(comm)}, nil
}

func cutWhitespace(s string) (string, string, bool) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", "", false
	}
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], strings.TrimLeft(s[i:], " \t"), true
}

func lookupProcess(ctx context.Context, pid int) (procInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "ppid=,tty=,comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return procInfo{}, err
	}
	info, err := parsePSLine(string(out))
	if err != nil {
		return procInfo{}, err
	}
	if proc, procErr := process.NewProcessWithContext(ctx, int32(pid)); procErr == nil { //nolint:gosec // PID fits in int32 on Unix.
		info.name, _ = proc.NameWithContext(ctx)
		info.argv, _ = proc.CmdlineSliceWithContext(ctx)
	}
	if info.name == "" {
		info.name = filepath.Base(info.comm)
	}
	return info, nil
}

func writePaneTTY(ctx context.Context, targets paneTargets, seq string) error {
	ctx, cancel := context.WithTimeout(ctx, paneLookupBudget)
	defer cancel()
	ttyPath, ok := resolvePaneTTY(ctx, os.Getpid(), targets, lookupProcess)
	if !ok {
		return nil
	}
	return writeTTYNonBlocking(ttyPath, []byte(seq))
}

// writeTTYNonBlocking writes seq to a verified same-UID character device using
// raw nonblocking syscalls so Go's runtime netpoller never parks the hook on a
// backpressured PTY until the agent kills it. Backpressure (EAGAIN/EWOULDBLOCK)
// drops the best-effort report immediately.
func writeTTYNonBlocking(ttyPath string, data []byte) error {
	fd, err := syscall.Open(ttyPath, syscall.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFCHR {
		return nil
	}
	if st.Uid != uint32(os.Geteuid()) { //nolint:gosec // Effective UID fits in uint32 on Unix.
		return nil
	}

	remaining := data
	for attempts := 0; len(remaining) > 0 && attempts < maxWriteAttempts; attempts++ {
		n, writeErr := syscall.Write(fd, remaining)
		if n > 0 {
			remaining = remaining[n:]
		}
		if writeErr == nil {
			if n == 0 {
				return nil
			}
			continue
		}
		if errors.Is(writeErr, syscall.EINTR) {
			continue
		}
		if errors.Is(writeErr, syscall.EAGAIN) || errors.Is(writeErr, syscall.EWOULDBLOCK) {
			return nil
		}
		return writeErr
	}
	return nil
}
