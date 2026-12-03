//go:build unix

package agentstate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type procInfo struct {
	ppid int
	tty  string
	comm string
}

var validTTYPattern = regexp.MustCompile(`^[A-Za-z0-9/_-]+$`)

const maxAncestorHops = 32

func validTTYName(tty string) bool {
	if tty == "" || tty == "?" || tty == "??" || strings.Contains(tty, "..") || strings.HasPrefix(tty, "/") {
		return false
	}
	return validTTYPattern.MatchString(tty)
}

// resolveRexPaneTTY walks ancestors from pid to find the controlling TTY of
// the pane running beneath the rex server process. It refuses to return any
// TTY unless a rex server process is strictly above the TTY holder, and never
// uses the rex server's own TTY.
func resolveRexPaneTTY(
	ctx context.Context,
	pid int,
	lookup func(context.Context, int) (procInfo, error),
) (string, bool) {
	var foundTTY string
	for range maxAncestorHops {
		if pid <= 1 {
			return "", false
		}
		info, err := lookup(ctx, pid)
		if err != nil {
			return "", false
		}
		if filepath.Base(strings.TrimSpace(info.comm)) == "rex" {
			return foundTTY, foundTTY != ""
		}
		if foundTTY == "" && validTTYName(info.tty) {
			foundTTY = "/dev/" + info.tty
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
	return parsePSLine(string(out))
}

func writeRexPaneTTY(ctx context.Context, seq string) error {
	ttyPath, ok := resolveRexPaneTTY(ctx, os.Getpid(), lookupProcess)
	if !ok {
		return nil
	}
	f, err := os.OpenFile(ttyPath, os.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0) //nolint:gosec // Validated /dev/<tty> verified as same-UID char device below.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) { //nolint:gosec // Effective UID fits in uint32 on Unix.
		return nil
	}
	_, err = f.WriteString(seq)
	return err
}
