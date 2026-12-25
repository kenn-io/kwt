//go:build unix

package ssh

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func newManagerDirectory() (string, error) {
	return os.MkdirTemp("/tmp", "kwt-ssh-")
}

// checkManagerDirectory makes sure that the folder still belongs to this
// account. It holds SSH control sockets and private files in a shared place.
func checkManagerDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0o700 || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("SSH folder %s is not private to this account; restart the kwt daemon", path)
	}
	return nil
}
