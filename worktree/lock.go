package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fslink"
	"golang.org/x/sync/semaphore"
)

const (
	lockHolderSuffix     = ".holder"
	maxLockHolderBytes   = 4 << 10
	maxHolderCommandSize = 256
)

// LockHolder identifies the process holding a repository mutation lock.
type LockHolder struct {
	PID     int    `json:"pid"`
	Command string `json:"command,omitempty"`
}

// LockWaitError reports that waiting for a repository mutation lock ended due
// to deadline expiry or cancellation, including the observed holder when available.
type LockWaitError struct {
	Path   string
	Holder *LockHolder
	Err    error
}

func (e *LockWaitError) Error() string {
	if e.Holder != nil && e.Holder.PID > 0 {
		if e.Holder.Command != "" {
			return fmt.Sprintf("lock worktree mutations (held by pid %d, %s): %v", e.Holder.PID, e.Holder.Command, e.Err)
		}
		return fmt.Sprintf("lock worktree mutations (held by pid %d): %v", e.Holder.PID, e.Err)
	}
	return fmt.Sprintf("lock worktree mutations: %v", e.Err)
}

func (e *LockWaitError) Unwrap() error { return e.Err }

type lockHolderRecord struct {
	PID          int    `json:"pid"`
	CreateTimeMS int64  `json:"create_time_ms,omitempty"`
	Command      string `json:"command,omitempty"`
}

type repositoryLock struct {
	local    *semaphore.Weighted
	file     *flock.Flock
	holderMu sync.Mutex
	holder   *LockHolder
}

func (l *repositoryLock) setHolder(holder *LockHolder) {
	l.holderMu.Lock()
	defer l.holderMu.Unlock()
	if holder == nil {
		l.holder = nil
		return
	}
	copied := *holder
	l.holder = &copied
}

func (l *repositoryLock) currentHolder() *LockHolder {
	l.holderMu.Lock()
	defer l.holderMu.Unlock()
	if l.holder == nil {
		return nil
	}
	copied := *l.holder
	return &copied
}

func (c *Coordinator) lock(path string) *repositoryLock {
	c.mu.Lock()
	defer c.mu.Unlock()
	if lock := c.locks[path]; lock != nil {
		return lock
	}
	lock := &repositoryLock{local: semaphore.NewWeighted(1), file: flock.New(path, flock.SetPermissions(0o600))}
	c.locks[path] = lock
	return lock
}

// WithLock holds the existing on-disk mutation lock until fn returns.
func (r *Repository) WithLock(ctx context.Context, fn func(*Scope) error) error {
	if fn == nil {
		return errors.New("worktree scope callback is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.coordinator.withFileLock(ctx, filepath.Join(r.lockDir, r.coordinator.policy.FileName), func() error {
		scope := &Scope{repo: r}
		scope.active.Store(true)
		defer scope.active.Store(false)
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(scope)
	})
}

// activeCreation never waits: a checkout hook can be waiting for this scope.
func (s *Scope) activeCreation() (string, error) {
	policy := s.repo.coordinator.policy
	if policy.CreationLockName == "" {
		return "", nil
	}
	lock := flock.New(filepath.Join(s.repo.lockDir, policy.CreationLockName), flock.SetPermissions(0o600))
	available, err := lock.TryLock()
	if err != nil {
		return "", fmt.Errorf("inspect worktree creation: %w", err)
	}
	record := filepath.Join(s.repo.lockDir, policy.CreationPathName)
	if available {
		removeErr := os.Remove(record)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return "", errors.Join(removeErr, lock.Unlock())
	}
	data, err := fslink.ReadFile(record)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return "", fmt.Errorf("worktree creation in progress: %w", errors.Join(errors.New("reservation unavailable"), err))
	}
	return strings.TrimSpace(string(data)), nil
}

func isLockWaitContextError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func (c *Coordinator) withFileLock(ctx context.Context, path string, fn func() error) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock := c.lock(path)
	if err = lock.local.Acquire(ctx, 1); err != nil {
		if isLockWaitContextError(err) {
			holder := lock.currentHolder()
			if holder == nil {
				holder = observeLockHolder(ctx, path)
			}
			return &LockWaitError{Path: path, Holder: holder, Err: err}
		}
		return err
	}
	defer lock.local.Release(1)
	locked, err := lock.file.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		if isLockWaitContextError(err) {
			return &LockWaitError{Path: path, Holder: observeLockHolder(ctx, path), Err: err}
		}
		return fmt.Errorf("lock worktree mutations: %w", err)
	}
	if !locked {
		ctxErr := ctx.Err()
		if isLockWaitContextError(ctxErr) {
			return &LockWaitError{Path: path, Holder: observeLockHolder(ctx, path), Err: ctxErr}
		}
		return fmt.Errorf("lock worktree mutations: %w", ctxErr)
	}
	record := currentLockHolderRecord(ctx)
	lock.setHolder(&LockHolder{PID: record.PID, Command: record.Command})
	wroteSidecar := writeLockHolder(path, record)
	defer func() {
		lock.setHolder(nil)
		if wroteSidecar {
			clearLockHolder(path)
		}
		err = errors.Join(err, lock.file.Unlock())
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	return fn()
}

var (
	currentHolderMu            sync.Mutex
	currentHolderCached        lockHolderRecord
	currentHolderHasCreateTime bool
)

func currentLockHolderRecord(ctx context.Context) lockHolderRecord {
	currentHolderMu.Lock()
	if currentHolderCached.PID != 0 && currentHolderHasCreateTime {
		cached := currentHolderCached
		currentHolderMu.Unlock()
		return cached
	}
	currentHolderMu.Unlock()

	pid := os.Getpid()
	record := lockHolderRecord{
		PID:     pid,
		Command: sanitizeLockCommand(formatProcessArgs(os.Args)),
	}
	// Process-lifetime holder metadata is cached for subsequent lock waits and
	// must not fail because a single caller's context cancels right after locking.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 200*time.Millisecond)
	defer cancel()
	if proc, err := process.NewProcessWithContext(lookupCtx, int32(pid)); err == nil {
		if created, err := proc.CreateTimeWithContext(lookupCtx); err == nil && created > 0 {
			record.CreateTimeMS = created
		}
	}

	currentHolderMu.Lock()
	currentHolderCached = record
	if record.CreateTimeMS > 0 {
		currentHolderHasCreateTime = true
	}
	currentHolderMu.Unlock()
	return record
}

var (
	knownKWTCommands = map[string]map[string]struct{}{
		"add":        nil,
		"agent-hook": {"install": {}, "status": {}, "uninstall": {}, "remove": {}, "check": {}},
		"branches":   nil,
		"cd":         nil,
		"changes":    nil,
		"completion": nil,
		"config":     {"get": {}, "set": {}, "trust": {}, "untrust": {}, "list": {}, "path": {}},
		"daemon":     {"start": {}, "stop": {}, "restart": {}, "status": {}, "logs": {}},
		"doctor":     nil,
		"exec":       nil,
		"get":        nil,
		"herdr":      {"ls": {}, "list": {}, "attach": {}, "kill": {}, "new": {}, "status": {}},
		"list":       nil,
		"open":       nil,
		"pr":         {"list": {}, "import": {}, "open": {}, "checkout": {}, "status": {}},
		"projects":   {"list": {}, "add": {}, "recover": {}, "remove": {}, "trust": {}},
		"prune":      nil,
		"remove":     nil,
		"rex":        {"ls": {}, "list": {}, "attach": {}, "new": {}, "kill": {}, "rename": {}, "close": {}, "status": {}},
		"serve":      nil,
		"session":    {"save": {}, "restore": {}, "list": {}, "ls": {}, "clear": {}},
		"ssh":        {"resolve": {}, "lease": {}, "exec": {}, "copy": {}, "status": {}},
		"status":     nil,
		"sync":       {"status": {}, "push": {}, "pull": {}, "publish": {}, "inspect": {}},
		"tmux":       {"ls": {}, "list": {}, "attach": {}, "kill": {}, "new": {}},
		"tui":        nil,
		"version":    nil,
		"workspace":  {"add": {}, "list": {}, "ls": {}, "remove": {}, "open": {}},
	}

	knownGitSubcommands = map[string]struct{}{
		"branch": {}, "checkout": {}, "clean": {}, "clone": {}, "commit": {},
		"fetch": {}, "fsck": {}, "gc": {}, "init": {}, "maintenance": {},
		"merge": {}, "pack-refs": {}, "prune": {}, "pull": {}, "push": {},
		"rebase": {}, "repack": {}, "reset": {}, "rev-parse": {}, "status": {},
		"submodule": {}, "worktree": {},
	}
)

// formatProcessArgs returns a redacted command summary: the executable basename
// plus allowlisted subcommand tokens for kwt and git, never user flags or payloads.
func formatProcessArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	base := filepath.Base(strings.TrimSpace(args[0]))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	normalized := strings.ToLower(strings.TrimSuffix(base, ".exe"))
	switch normalized {
	case "kwt":
		if len(args) < 2 {
			return base
		}
		first := strings.TrimSpace(args[1])
		subcommands, ok := knownKWTCommands[first]
		if !ok {
			return base
		}
		if len(args) >= 3 && len(subcommands) > 0 {
			second := strings.TrimSpace(args[2])
			if _, ok := subcommands[second]; ok {
				return base + " " + first + " " + second
			}
		}
		return base + " " + first
	case "git":
		if len(args) >= 2 {
			first := strings.TrimSpace(args[1])
			if _, ok := knownGitSubcommands[first]; ok {
				return base + " " + first
			}
		}
		return base
	default:
		return base
	}
}

func sanitizeLockCommand(command string) string {
	var b strings.Builder
	b.Grow(min(len(command), maxHolderCommandSize))
	lastSpace := false
	for _, r := range strings.TrimSpace(command) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			r = ' '
		}
		if r == ' ' {
			if lastSpace {
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		if b.Len()+utf8.RuneLen(r) > maxHolderCommandSize {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func lockHolderPath(lockPath string) string {
	return lockPath + lockHolderSuffix
}

func writeLockHolder(lockPath string, record lockHolderRecord) bool {
	encoded, err := json.Marshal(record)
	if err != nil {
		return false
	}
	return atomicfile.WriteFile(
		lockHolderPath(lockPath),
		encoded,
		atomicfile.WithPrivate(),
		atomicfile.WithoutSync(),
	) == nil
}

func clearLockHolder(lockPath string) {
	_ = os.Remove(lockHolderPath(lockPath))
}

func observeLockHolder(ctx context.Context, lockPath string) *LockHolder {
	// Holder inspection runs after the caller's lock wait ended, so detach
	// cancellation under a short fixed deadline.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	defer cancel()
	if holder := readLockHolderFile(lookupCtx, lockPath); holder != nil {
		return holder
	}
	return observePlatformLockHolder(lookupCtx, lockPath)
}

func readLockHolderFile(ctx context.Context, lockPath string) *LockHolder {
	file, err := fslink.OpenRegular(lockHolderPath(lockPath))
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxLockHolderBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxLockHolderBytes {
		return nil
	}
	var record lockHolderRecord
	if err := json.Unmarshal(data, &record); err != nil || record.PID <= 0 || record.CreateTimeMS <= 0 {
		return nil
	}
	proc, err := process.NewProcessWithContext(ctx, int32(record.PID))
	if err != nil {
		return nil
	}
	created, err := proc.CreateTimeWithContext(ctx)
	if err != nil || created != record.CreateTimeMS {
		return nil
	}
	command := sanitizeLockCommand(record.Command)
	if command == "" {
		command = readProcessCommand(ctx, proc)
	}
	return &LockHolder{PID: record.PID, Command: command}
}

func readProcessCommand(ctx context.Context, proc *process.Process) string {
	if args, err := proc.CmdlineSliceWithContext(ctx); err == nil && len(args) > 0 {
		if formatted := sanitizeLockCommand(formatProcessArgs(args)); formatted != "" {
			return formatted
		}
	}
	if name, err := proc.NameWithContext(ctx); err == nil {
		return sanitizeLockCommand(filepath.Base(name))
	}
	return ""
}
