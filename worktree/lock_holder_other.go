//go:build !linux

package worktree

import "context"

func observePlatformLockHolder(context.Context, string) *LockHolder {
	return nil
}
