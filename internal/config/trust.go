package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gofrs/flock"
	"go.kenn.io/kwt/internal/utils"
	"golang.org/x/term"
)

const (
	trustStoreFilename = "trusted_configs.json"
	trustStoreVersion  = 1
	trustStorePerm     = 0o600
	promptPreviewLimit = 4096 // Cap prompt file preview at 4 KiB to avoid flooding the terminal with a hostile or accidentally-large .kwt.toml, which could scroll the [y/N] prompt off-screen.
)

// TrustPrompter asks a person whether to trust a config file.
type TrustPrompter interface {
	PromptTrust(absPath string, content []byte) (bool, error)
}

// TrustStore manages trusted local `.kwt.toml` files keyed by (absolute path, sha256).
// Zero value is useful: an empty, in-memory-only store.
type TrustStore struct {
	path    string
	entries []trustEntry
}

type trustEntry struct {
	Path      string    `json:"path"`
	SHA256    string    `json:"sha256"`
	TrustedAt time.Time `json:"trusted_at"`
}

type trustFile struct {
	Version int          `json:"version"`
	Entries []trustEntry `json:"entries"`
}

// LoadTrustStore reads the trust store from disk.
// Missing file → empty store, not an error.
// Malformed JSON or unknown version → empty store (non-fatal; startup must not be blocked).
func LoadTrustStore(path string) (*TrustStore, error) {
	s := &TrustStore{path: path}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read trust store %s: %w", path, err)
	}
	if len(data) == 0 {
		return s, nil
	}

	var tf trustFile
	if err := json.Unmarshal(data, &tf); err != nil {
		fmt.Fprintf(os.Stderr, "kwt: ignoring malformed trust store %s: %v\n", path, err)
		return s, nil
	}
	if tf.Version != trustStoreVersion {
		fmt.Fprintf(os.Stderr, "kwt: ignoring trust store %s with unknown version %d\n", path, tf.Version)
		return s, nil
	}

	s.entries = tf.Entries
	return s, nil
}

// IsTrusted reports whether (absPath, sha256) is registered.
func (s *TrustStore) IsTrusted(absPath, sha256 string) bool {
	if s == nil {
		return false
	}
	for _, e := range s.entries {
		if e.SHA256 == sha256 && sameTrustPath(e.Path, absPath) {
			return true
		}
	}
	return false
}

// Add registers (absPath, sha256) as trusted and persists to disk with a
// lock-scoped reload and atomic rename.
// Refuses to write if the trust store path is a symlink (anti-tampering).
// If s.path is empty, the store is in-memory only and Add just updates entries.
func (s *TrustStore) Add(absPath, sha256 string) error {
	if s.path == "" {
		s.add(absPath, sha256, time.Now().UTC())
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("create trust store dir: %w", err)
	}
	lock := flock.New(s.path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("lock trust store: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	current, err := LoadTrustStore(s.path)
	if err != nil {
		return err
	}
	current.add(absPath, sha256, time.Now().UTC())
	if err := current.save(); err != nil {
		return err
	}
	s.entries = current.entries
	return nil
}

func (s *TrustStore) add(absPath, sha256 string, now time.Time) {
	// Update or insert entry (dedupe by path; sha256 may differ).
	replaced := false
	for i := range s.entries {
		if sameTrustPath(s.entries[i].Path, absPath) {
			s.entries[i].SHA256 = sha256
			s.entries[i].TrustedAt = now
			replaced = true
			break
		}
	}
	if !replaced {
		s.entries = append(s.entries, trustEntry{
			Path:      absPath,
			SHA256:    sha256,
			TrustedAt: now,
		})
	}
}

// sameTrustPath matches exact paths, plus other spellings of one path on macOS.
func sameTrustPath(recorded, path string) bool {
	return recorded == path || utils.StoredPath(recorded) == utils.StoredPath(path)
}

// save serializes entries and writes them atomically.
func (s *TrustStore) save() error {
	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write trust store: %s is a symlink", s.path)
		}
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create trust store dir: %w", err)
	}

	tf := trustFile{
		Version: trustStoreVersion,
		Entries: s.entries,
	}
	data, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal trust store: %w", err)
	}

	// os.CreateTemp uses O_CREATE|O_EXCL with a random suffix and mode 0600,
	// so an attacker cannot pre-place a symlink at the temp path to redirect
	// the write through.
	f, err := os.CreateTemp(dir, filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create trust store temp: %w", err)
	}
	tmpPath := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write trust store temp: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close trust store temp: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename trust store: %w", err)
	}
	return nil
}

// defaultTrustStorePath returns the canonical trust store location under the kwt config dir.
func defaultTrustStorePath() string {
	return filepath.Join(getConfigDir(), trustStoreFilename)
}

// computeSHA256 returns the hex-encoded SHA-256 of data.
// Bytes-only variant (intentional: no path-taking helper, to avoid TOCTOU between hash and parse).
func computeSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// normalizeConfigPath returns the absolute, symlink-resolved path for a local config file.
// Returns an error if the resolved target is not a regular file (directory / FIFO / socket / device).
func normalizeConfigPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("abs path %s: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks %s: %w", abs, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", resolved, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file (mode %s)", resolved, info.Mode())
	}
	return resolved, nil
}

// isStdinInteractive reports whether stdin is attached to a terminal.
func isStdinInteractive() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// stdioPrompter asks the user via stdin/stderr. Never writes to stdout —
// shell integration (`kwt cd`, completion) uses stdout as a protocol.
type stdioPrompter struct {
	in  io.Reader
	out io.Writer
}

func newStdioPrompter() *stdioPrompter {
	return &stdioPrompter{in: os.Stdin, out: os.Stderr}
}

// PromptTrust shows the file contents and asks for trust confirmation.
// Returns true only on "y" / "yes" (case-insensitive). EOF / error → false.
//
// The file content is untrusted input. Control bytes (C0/C1 escapes, DEL, CR)
// are escaped before output so ANSI/OSC sequences in a malicious .kwt.toml
// cannot clear the screen, move the cursor, or forge the [y/N] prompt.
func (p *stdioPrompter) PromptTrust(absPath string, content []byte) (bool, error) {
	preview := content
	truncated := false
	if len(preview) > promptPreviewLimit {
		preview = preview[:promptPreviewLimit]
		truncated = true
	}

	return p.PromptTrustPreview(
		absPath,
		len(content),
		sanitizeForTerminal(string(preview)),
		truncated,
	)
}

func (p *stdioPrompter) PromptTrustPreview(
	absPath string,
	size int,
	preview string,
	truncated bool,
) (bool, error) {
	var b strings.Builder
	b.WriteString("\nkwt: untrusted local config detected:\n")
	fmt.Fprintf(&b, "  path: %s\n", sanitizeForTerminal(absPath))
	fmt.Fprintf(&b, "  size: %d bytes\n\n", size)
	b.WriteString("--- file contents ---\n")
	lines := writeNumberedLines(&b, strings.TrimRight(preview, "\n"))
	if truncated {
		fmt.Fprintf(&b, "... (truncated, showing first %d of %d bytes)\n", promptPreviewLimit, size)
	}
	b.WriteString("--------------------\n\n")
	if truncated {
		// A "y" here would trust settings that were never on screen.
		fmt.Fprintf(&b, "This file is too long to review here, so kwt skips it.\nTo trust it, read the whole file, then run: kwt config trust --yes %s\n",
			sanitizeForTerminal(utils.QuoteShellPath(absPath)))
		_, err := io.WriteString(p.out, b.String())
		return false, err
	}
	fmt.Fprintf(&b, "Trust this file (%d lines) and load it? [y/N]: ", lines)
	if _, err := io.WriteString(p.out, b.String()); err != nil {
		return false, fmt.Errorf("write prompt: %w", err)
	}

	var response string
	if _, err := fmt.Fscanln(p.in, &response); err != nil {
		return false, nil
	}
	response = strings.ToLower(strings.TrimSpace(response))
	return response == "y" || response == "yes", nil
}

// writeNumberedLines writes text with line numbers and returns the number of
// lines. It folds long runs of blank lines, which could otherwise move the
// settings above them off the screen.
func writeNumberedLines(b *strings.Builder, text string) int {
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		end := i
		for end < len(lines) && strings.TrimSpace(lines[end]) == "" {
			end++
		}
		if end-i > 3 {
			fmt.Fprintf(b, "     | (lines %d to %d are blank)\n", i+1, end)
			i = end - 1
			continue
		}
		fmt.Fprintf(b, "%4d | %s\n", i+1, lines[i])
	}
	return len(lines)
}

// PromptTrustRequirement renders a daemon-provided, already bounded and
// sanitized trust requirement using the ordinary foreground prompt.
func PromptTrustRequirement(requirement TrustRequiredError) (bool, error) {
	return newStdioPrompter().PromptTrustPreview(
		requirement.Path,
		requirement.Size,
		requirement.Preview,
		requirement.Truncated,
	)
}

// sanitizeForTerminal replaces terminal control characters with a visible
// `\xHH` escape so untrusted input cannot inject ANSI/OSC sequences, overwrite
// output via carriage return, or otherwise forge the surrounding prompt.
// Invisible characters become `\uHHHH`, because some change the order in which
// text is shown, so a setting could look like something else. Tab
// and newline pass through unchanged since they are needed for normal layout.
// C1 controls (U+0080–U+009F) are also escaped because modern terminals still
// honor them when they arrive via UTF-8 (`0xC2 0x80`..`0xC2 0x9F`).
func sanitizeForTerminal(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f):
			fmt.Fprintf(&b, "\\x%02x", r)
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			// Without the quotes, this is Go's \u or \U escape.
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
