//go:build !darwin

package utils

// StoredPath returns path unchanged: only macOS needs the volume's spelling.
func StoredPath(path string) string { return path }

// DiskPath returns path unchanged for the same reason.
func DiskPath(path string) string { return path }
