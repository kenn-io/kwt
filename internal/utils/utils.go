// Package utils provides generic utility functions for the kwt application.
package utils

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// Filter returns a new slice containing only elements that match the predicate.
func Filter[T any](slice []T, predicate func(T) bool) []T {
	result := make([]T, 0, len(slice))
	for _, item := range slice {
		if predicate(item) {
			result = append(result, item)
		}
	}
	return result
}

// Map transforms a slice of one type to a slice of another type.
func Map[T, U any](slice []T, transform func(T) U) []U {
	result := make([]U, len(slice))
	for i, item := range slice {
		result[i] = transform(item)
	}
	return result
}

// Find returns the first element in the slice that matches the predicate,
// along with a boolean indicating whether such an element was found.
func Find[T any](slice []T, predicate func(T) bool) (T, bool) {
	var zero T
	for _, item := range slice {
		if predicate(item) {
			return item, true
		}
	}
	return zero, false
}

// Unique returns a new slice with duplicate elements removed.
func Unique[T comparable](slice []T) []T {
	seen := make(map[T]bool)
	result := make([]T, 0, len(slice))
	for _, item := range slice {
		if !seen[item] {
			seen[item] = true
			result = append(result, item)
		}
	}
	return result
}

// KWTHome returns kwt's home directory: KWT_HOME, or ~/.config/kwt.
func KWTHome() string {
	if kwtHome := os.Getenv("KWT_HOME"); kwtHome != "" {
		if expanded, err := ExpandPath(kwtHome); err == nil {
			return expanded
		}
		return kwtHome
	}

	home, err := os.UserHomeDir()
	if err != nil {
		// Fallback to current directory if home is not available
		return filepath.Join(".", ".config", "kwt")
	}
	return filepath.Join(home, ".config", "kwt")
}

// ExpandPath expands environment variables, tilde (~), and converts relative paths to absolute paths.
// It returns an error if the path cannot be expanded.
func ExpandPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}

	path, err := ExpandPathReferences(path)
	if err != nil {
		return "", err
	}

	// Step 3: Convert to absolute path if relative
	if !filepath.IsAbs(path) {
		absPath, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("failed to get absolute path: %w", err)
		}
		path = absPath
	}

	return path, nil
}

// ExpandExistingPath expands path unless something exists at the absolute path
// as written. kwt names worktree folders after branches, and a branch name can
// hold a "$". Expanding such a path would select another folder or show the
// variable's value.
func ExpandExistingPath(path string, expand func(string) (string, error)) (string, error) {
	if filepath.IsAbs(path) && strings.Contains(path, "$") {
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		}
	}
	return expand(path)
}

// ExpandPathReferences expands environment variables and a leading tilde. It
// leaves a relative path relative, for callers that choose its starting folder.
func ExpandPathReferences(path string) (string, error) {
	// Step 1: Expand environment variables
	path = os.ExpandEnv(path)

	// Step 2: Expand tilde (~)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get home directory: %w", err)
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, path[2:])
		}
	}

	return path, nil
}

// CanonicalPath normalizes a filesystem path for identity comparison:
// absolute, symlink-resolved when the path exists, and cleaned. Two paths that
// name the same directory compare equal even when one goes through a symlink
// (e.g. /tmp vs /private/tmp on macOS) or, on macOS, spells it in another letter
// case or Unicode form. Best effort: a path that cannot be resolved is still
// cleaned and returned.
func CanonicalPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return StoredPath(filepath.Clean(path))
}

// PathKey returns a canonical path key suitable for identity maps. Windows
// filesystem paths compare case-insensitively and Git may vary separators.
func PathKey(path string) string {
	return platformPathKey(CanonicalPath(path), runtime.GOOS)
}

// RecordedPathKey applies the platform's comparison rules to path as written.
// Unlike PathKey, its result does not change when the path is created or removed.
func RecordedPathKey(path string) string {
	return platformPathKey(path, runtime.GOOS)
}

func platformPathKey(path string, goos string) string {
	if goos == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

// IsSameOrChildPath reports whether path names parent or a directory nested
// inside it. Both sides are canonicalized first, so a launch directory reached
// through a symlink still matches the worktree that contains it.
func IsSameOrChildPath(path, parent string) bool {
	if path == "" || parent == "" {
		return false
	}
	return isSameOrChildPath(CanonicalPath(path), CanonicalPath(parent))
}

// IsSameOrChildPathLexical compares recorded paths without following symlinks.
func IsSameOrChildPathLexical(path, parent string) bool {
	if path == "" || parent == "" {
		return false
	}
	path, pathErr := filepath.Abs(path)
	parent, parentErr := filepath.Abs(parent)
	if pathErr != nil || parentErr != nil {
		return false
	}
	return isSameOrChildPath(path, parent)
}

func isSameOrChildPath(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// TildePath replaces the home directory portion of a path with ~.
// If the path doesn't start with the home directory, it returns the original path.
func TildePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}

	// Ensure we have clean paths for comparison
	cleanPath := filepath.Clean(path)
	cleanHome := filepath.Clean(home)

	// Check if the path starts with the home directory
	if strings.HasPrefix(cleanPath, cleanHome) {
		// Check if it's exactly the home directory or has a path separator after it
		if len(cleanPath) == len(cleanHome) {
			return "~"
		}
		if len(cleanPath) > len(cleanHome) && cleanPath[len(cleanHome)] == filepath.Separator {
			return filepath.ToSlash("~" + cleanPath[len(cleanHome):])
		}
	}

	return path
}

// mustReadRandom reads random bytes and panics if crypto/rand fails.
// A crypto/rand failure indicates a serious system issue that cannot be recovered.
func mustReadRandom(b []byte) {
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failure: %v", err))
	}
}

// GenerateID generates a random ID (12 hex characters).
func GenerateID() string {
	b := make([]byte, 6)
	mustReadRandom(b)
	return hex.EncodeToString(b)
}

// GenerateShortID generates a short random ID (6 hex characters).
func GenerateShortID() string {
	b := make([]byte, 3)
	mustReadRandom(b)
	return hex.EncodeToString(b)
}

// GenerateUUID generates a UUID-like string.
func GenerateUUID() string {
	b := make([]byte, 16)
	mustReadRandom(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// MatchPath checks if a path matches a pattern using doublestar.Match.
// Supports:
//   - * (any sequence of non-separator characters)
//   - ** (any sequence of characters including separators, for recursive matching)
//   - ? (any single non-separator character)
//   - [abc] (character class)
//
// A path equal to the pattern always matches, because folder names can contain
// these characters. If the pattern contains none of them, nothing else matches.
func MatchPath(pattern, path string) bool {
	// Git and filepath use different separators on Windows.
	pattern, path = filepath.ToSlash(pattern), filepath.ToSlash(path)
	if pattern == path {
		return true
	}
	if !strings.ContainsAny(pattern, "*?[") {
		return false
	}

	matched, err := doublestar.Match(pattern, path)
	return err == nil && matched
}

// SanitizeForFilesystem converts strings to filesystem-safe names by replacing problematic characters.
func SanitizeForFilesystem(input string) string {
	// Replace problematic characters
	replacements := map[string]string{
		"/":  "-",
		"\\": "-",
		":":  "-",
		"*":  "-",
		"?":  "-",
		"\"": "-",
		"<":  "-",
		">":  "-",
		"|":  "-",
	}

	result := input
	for old, new := range replacements {
		result = strings.ReplaceAll(result, old, new)
	}

	return result
}

// EscapeForShell escapes a string for safe shell usage by escaping special characters.
func EscapeForShell(s string) string {
	// Replace problematic characters with escaped versions
	s = strings.ReplaceAll(s, `\`, `\\`)  // Escape backslashes first
	s = strings.ReplaceAll(s, `"`, `\"`)  // Escape double quotes
	s = strings.ReplaceAll(s, `$`, `\$`)  // Escape dollar signs (variable expansion)
	s = strings.ReplaceAll(s, "`", "\\`") // Escape backticks (command substitution)
	return s
}

// QuoteShellPath quotes a path for a command that kwt prints: for PowerShell on
// Windows, and for a POSIX shell elsewhere.
func QuoteShellPath(path string) string {
	if runtime.GOOS == "windows" {
		return quotePowerShellPath(path)
	}
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func quotePowerShellPath(path string) string {
	// PowerShell also recognizes typographic single quotes as delimiters.
	return "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(path) + "'"
}
