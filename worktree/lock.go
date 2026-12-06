package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/shirou/gopsutil/v4/process"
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

// LockTimeoutError reports that acquiring a repository mutation lock timed out,
// including the observed holder when available.
type LockTimeoutError struct {
	Path   string
	Holder *LockHolder
	Err    error
}

func (e *LockTimeoutError) Error() string {
	if e.Holder != nil && e.Holder.PID > 0 {
		if e.Holder.Command != "" {
			return fmt.Sprintf("lock worktree mutations (held by pid %d, %s): %v", e.Holder.PID, e.Holder.Command, e.Err)
		}
		return fmt.Sprintf("lock worktree mutations (held by pid %d): %v", e.Holder.PID, e.Err)
	}
	return fmt.Sprintf("lock worktree mutations: %v", e.Err)
}

func (e *LockTimeoutError) Unwrap() error { return e.Err }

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

func (c *Coordinator) withFileLock(ctx context.Context, path string, fn func() error) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock := c.lock(path)
	if err = lock.local.Acquire(ctx, 1); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			holder := lock.currentHolder()
			if holder == nil {
				holder = observeLockHolder(ctx, path)
			}
			return &LockTimeoutError{Path: path, Holder: holder, Err: err}
		}
		return err
	}
	defer lock.local.Release(1)
	locked, err := lock.file.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &LockTimeoutError{Path: path, Holder: observeLockHolder(ctx, path), Err: err}
		}
		return fmt.Errorf("lock worktree mutations: %w", err)
	}
	if !locked {
		ctxErr := ctx.Err()
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &LockTimeoutError{Path: path, Holder: observeLockHolder(ctx, path), Err: ctxErr}
		}
		return fmt.Errorf("lock worktree mutations: %w", ctxErr)
	}
	self := currentLockHolderRecord()
	lock.setHolder(&LockHolder{PID: self.PID, Command: self.Command})
	writeLockHolder(path, self)
	defer func() {
		clearLockHolder(path)
		lock.setHolder(nil)
		err = errors.Join(err, lock.file.Unlock())
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	return fn()
}

var currentLockHolderRecord = sync.OnceValue(func() lockHolderRecord {
	pid := os.Getpid()
	record := lockHolderRecord{
		PID:     pid,
		Command: sanitizeLockCommand(formatProcessArgs(os.Args)),
	}
	// Process creation time is static metadata for our own PID; a short
	// detached lookup avoids borrowing a caller's potentially canceled context.
	lookupCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if proc, err := process.NewProcessWithContext(lookupCtx, int32(pid)); err == nil {
		if created, err := proc.CreateTimeWithContext(lookupCtx); err == nil && created > 0 {
			record.CreateTimeMS = created
		}
	}
	return record
})

func formatProcessArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	parts := make([]string, 0, len(args))
	parts = append(parts, filepath.Base(args[0]))
	for _, arg := range args[1:] {
		if strings.TrimSpace(arg) == "" {
			continue
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

func sanitizeLockCommand(command string) string {
	var b strings.Builder
	b.Grow(min(len(command), maxHolderCommandSize))
	lastSpace := false
	for _, r := range strings.TrimSpace(command) {
		if r < 0x20 || r == 0x7f {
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
		if b.Len()+len(string(r)) > maxHolderCommandSize {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func lockHolderPath(lockPath string) string {
	return lockPath + lockHolderSuffix
}

func writeLockHolder(lockPath string, record lockHolderRecord) {
	encoded, err := json.Marshal(record)
	if err != nil {
		return
	}
	_ = os.WriteFile(lockHolderPath(lockPath), encoded, 0o600)
}

func clearLockHolder(lockPath string) {
	_ = os.Remove(lockHolderPath(lockPath))
}

func observeLockHolder(ctx context.Context, lockPath string) *LockHolder {
	// Holder inspection runs after the caller's lock wait already timed out,
	// so detach cancellation under a short fixed deadline.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	defer cancel()
	if holder := readLockHolderFile(lookupCtx, lockPath); holder != nil {
		return holder
	}
	return observePlatformLockHolder(lookupCtx, lockPath)
}

func readLockHolderFile(ctx context.Context, lockPath string) *LockHolder {
	data, err := fslink.ReadFile(lockHolderPath(lockPath))
	if err != nil || len(data) == 0 || len(data) > maxLockHolderBytes {
		return nil
	}
	var record lockHolderRecord
	if err := json.Unmarshal(data, &record); err != nil || record.PID <= 0 {
		return nil
	}
	proc, err := process.NewProcessWithContext(ctx, int32(record.PID))
	if err != nil {
		return nil
	}
	if record.CreateTimeMS > 0 {
		created, err := proc.CreateTimeWithContext(ctx)
		if err != nil || created != record.CreateTimeMS {
			return nil
		}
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
	if cmdline, err := proc.CmdlineWithContext(ctx); err == nil && cmdline != "" {
		if formatted := sanitizeLockCommand(cmdline); formatted != "" {
			return formatted
		}
	}
	if name, err := proc.NameWithContext(ctx); err == nil {
		return sanitizeLockCommand(name)
	}
	return ""
}
