package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

const sentinelPath = "bench/sentinel.txt"

func checkFile(root string, entry manifestEntry) error {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(entry.Path)))
	if err != nil {
		return fmt.Errorf("read %s: %w", entry.Path, err)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != entry.Bytes || hex.EncodeToString(sum[:]) != entry.SHA256 {
		return fmt.Errorf("content mismatch: %s", entry.Path)
	}
	return nil
}

func checkChild(root string, manifest []manifestEntry, runID string) error {
	var sentinel *manifestEntry
	for i := range manifest {
		if manifest[i].Path == sentinelPath {
			sentinel = &manifest[i]
			break
		}
	}
	if sentinel == nil {
		return fmt.Errorf("sentinel missing from manifest")
	}
	if err := checkFile(root, *sentinel); err != nil {
		return err
	}
	path := filepath.Join(root, filepath.FromSlash(sentinelPath))
	if err := os.WriteFile(path, []byte(runID), 0600); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(data) != runID {
		return fmt.Errorf("sentinel reread mismatch")
	}
	for _, entry := range manifest {
		if entry.Path == sentinelPath {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(entry.Path)))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != entry.Bytes {
			return fmt.Errorf("size mismatch: %s", entry.Path)
		}
	}
	return nil
}

// checkManifest verifies every copy after all children have reached the barrier.
func checkManifest(root string, manifest []manifestEntry, sentinel string) error {
	for _, entry := range manifest {
		if entry.Path == sentinelPath {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(entry.Path)))
			if err != nil {
				return err
			}
			if string(data) != sentinel {
				return fmt.Errorf("sentinel mismatch")
			}
		} else if err := checkFile(root, entry); err != nil {
			return err
		}
	}
	return nil
}
