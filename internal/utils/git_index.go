package utils

import "os"

// CopyIndex copies a Git index file and keeps its modification time. Git
// compares it with each entry's time to notice a file that was rewritten just
// after it was staged; a newer copy would make Git treat that file as unchanged.
func CopyIndex(src, dst string) error {
	// Read the time first: if Git replaces src meanwhile, an older time is safe.
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0600); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
