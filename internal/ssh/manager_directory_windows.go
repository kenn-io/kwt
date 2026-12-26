//go:build windows

package ssh

import "os"

func newManagerDirectory() (string, error) {
	return os.MkdirTemp("", "kwt-ssh-")
}

// The temporary folder on Windows belongs to one account.
func checkManagerDirectory(string) error { return nil }
