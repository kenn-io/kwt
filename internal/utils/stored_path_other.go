//go:build !darwin

package utils

// StoredPath returns path unchanged: only macOS needs the volume's spelling.
func StoredPath(path string) string { return path }
