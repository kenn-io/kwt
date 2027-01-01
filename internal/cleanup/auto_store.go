package cleanup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const (
	cleanupSubdir       = "cleanup"
	historyFilename     = "history.jsonl"
	historyLockFilename = ".history.lock"
	sweepLockFilename   = ".sweep.lock"
	maxHistoryEntries   = 2000
	maxHistoryLineBytes = 512 << 10 // 512 KiB per JSONL line
	maxHistoryFileBytes = 8 << 20   // 8 MiB total file bound
)

// HistoryEntry records one completed automatic build-output deletion.
type HistoryEntry struct {
	Timestamp      time.Time `json:"timestamp"`
	Action         string    `json:"action"`
	WorktreePath   string    `json:"worktree_path"`
	RepositoryRoot string    `json:"repository_root,omitempty"`
	Branch         string    `json:"branch,omitempty"`
	RelativePath   string    `json:"relative_path"`
	ReclaimedBytes int64     `json:"reclaimed_bytes"`
	Reason         string    `json:"reason,omitempty"`
}

func cleanupStateDir(home string) string {
	return filepath.Join(home, cleanupSubdir)
}

func ensureCleanupStateDir(home string) (string, error) {
	dir := cleanupStateDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create cleanup state directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("stat cleanup state directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("cleanup state directory %s is not a real directory", dir)
	}
	return dir, nil
}

func checkRegularOrAbsent(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

func withHistoryLock(ctx context.Context, home string, exclusive bool, fn func(historyPath string) error) (resultErr error) {
	dir, err := ensureCleanupStateDir(home)
	if err != nil {
		return err
	}
	lockPath := filepath.Join(dir, historyLockFilename)
	if err := checkRegularOrAbsent(lockPath); err != nil {
		return fmt.Errorf("inspect history lock: %w", err)
	}
	fl := flock.New(lockPath, flock.SetPermissions(0o600))
	var locked bool
	if exclusive {
		locked, err = fl.TryLockContext(ctx, 25*time.Millisecond)
	} else {
		locked, err = fl.TryRLockContext(ctx, 25*time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("acquire history lock: %w", err)
	}
	if !locked {
		return errors.New("could not acquire cleanup history lock")
	}
	defer func() {
		if unlockErr := fl.Unlock(); unlockErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release history lock: %w", unlockErr))
		}
	}()
	historyPath := filepath.Join(dir, historyFilename)
	if err := checkRegularOrAbsent(historyPath); err != nil {
		return fmt.Errorf("inspect history file: %w", err)
	}
	return fn(historyPath)
}

// VerifyHistoryWritable validates that the cleanup history log is readable,
// well-formed, and writable before a sweep deletes any build outputs.
func VerifyHistoryWritable(ctx context.Context, home string) error {
	return withHistoryLock(ctx, home, true, func(historyPath string) error {
		if _, err := readHistoryLocked(historyPath); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(historyPath), ".kwt-history-probe-*.tmp")
		if err != nil {
			return fmt.Errorf("cleanup history directory is not writable: %w", err)
		}
		tmpPath := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil
	})
}

// AppendHistory atomically appends one entry to $KWT_HOME/cleanup/history.jsonl,
// enforcing both the entry-count cap and total byte-size cap so the log never
// exceeds the reader's size limit.
func AppendHistory(ctx context.Context, home string, entry HistoryEntry) error {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	line, err := marshalBoundedHistoryLine(entry)
	if err != nil {
		return err
	}
	return withHistoryLock(ctx, home, true, func(historyPath string) error {
		existing, err := readHistoryLinesLocked(historyPath)
		if err != nil {
			return err
		}
		lines := append(existing, line)
		if len(lines) > maxHistoryEntries {
			lines = lines[len(lines)-maxHistoryEntries:]
		}
		// Enforce the 8 MiB file bound by dropping the oldest lines first.
		totalBytes := 0
		for _, l := range lines {
			totalBytes += len(l) + 1
		}
		for len(lines) > 1 && totalBytes > maxHistoryFileBytes {
			totalBytes -= len(lines[0]) + 1
			lines = lines[1:]
		}

		tmp, err := os.CreateTemp(filepath.Dir(historyPath), ".kwt-history-*.tmp")
		if err != nil {
			return fmt.Errorf("create temp history file: %w", err)
		}
		tmpPath := tmp.Name()
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = os.Remove(tmpPath)
			}
		}()
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp history file: %w", err)
		}
		for _, l := range lines {
			if _, err := tmp.Write(l); err != nil {
				_ = tmp.Close()
				return fmt.Errorf("write temp history file: %w", err)
			}
			if _, err := tmp.Write([]byte{'\n'}); err != nil {
				_ = tmp.Close()
				return fmt.Errorf("write temp history newline: %w", err)
			}
		}
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("sync temp history file: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("close temp history file: %w", err)
		}
		if err := os.Rename(tmpPath, historyPath); err != nil {
			return fmt.Errorf("commit history file: %w", err)
		}
		cleanupTmp = false
		return nil
	})
}

// ReadHistory returns recorded cleanup history entries newest first (up to limit).
func ReadHistory(ctx context.Context, home string, limit int) ([]HistoryEntry, error) {
	dir := cleanupStateDir(home)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var entries []HistoryEntry
	if err := withHistoryLock(ctx, home, false, func(historyPath string) error {
		var err error
		entries, err = readHistoryLocked(historyPath)
		return err
	}); err != nil {
		return nil, err
	}
	slices.Reverse(entries)
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

func readHistoryLocked(historyPath string) ([]HistoryEntry, error) {
	lines, err := readHistoryLinesLocked(historyPath)
	if err != nil {
		return nil, err
	}
	entries := make([]HistoryEntry, 0, len(lines))
	for i, line := range lines {
		var entry HistoryEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, fmt.Errorf("decode cleanup history line %d: %w", i+1, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func readHistoryLinesLocked(historyPath string) ([][]byte, error) {
	f, err := os.Open(historyPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open cleanup history: %w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxHistoryFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read cleanup history: %w", err)
	}
	if len(raw) > maxHistoryFileBytes {
		return nil, fmt.Errorf("cleanup history %s exceeds %d bytes", historyPath, maxHistoryFileBytes)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	scanner.Buffer(make([]byte, 0, 64<<10), maxHistoryLineBytes+1)
	var lines [][]byte
	for scanner.Scan() {
		trimmed := strings.TrimSpace(scanner.Text())
		if trimmed == "" {
			continue
		}
		if !json.Valid([]byte(trimmed)) {
			return nil, fmt.Errorf("malformed JSON in cleanup history %s", historyPath)
		}
		lines = append(lines, []byte(trimmed))
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan cleanup history: %w", err)
	}
	return lines, nil
}

func marshalBoundedHistoryLine(entry HistoryEntry) ([]byte, error) {
	// Reserve 1 byte for the trailing newline so bufio.Scanner never rejects a
	// line at the exact maxHistoryLineBytes boundary.
	const maxPayload = maxHistoryLineBytes - 1
	data, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("encode cleanup history entry: %w", err)
	}
	if len(data) <= maxPayload {
		return data, nil
	}
	// Truncate the longest descriptive field to stay safely under maxPayload.
	if len(entry.Reason) > 4096 {
		entry.Reason = entry.Reason[:4096]
	}
	data, err = json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("encode cleanup history entry: %w", err)
	}
	if len(data) > maxPayload {
		return nil, fmt.Errorf("cleanup history entry exceeds %d bytes", maxPayload)
	}
	return data, nil
}
