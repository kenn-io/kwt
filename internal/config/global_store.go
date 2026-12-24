package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
)

type globalConfigStore struct {
	path string
}

var beforeConfigPublish = func(string, string) {}

func (s globalConfigStore) withLock(change func() error) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("create global config directory: %w", err)
	}
	lock := flock.New(s.path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("lock global config: %w", err)
	}
	defer func() { _ = lock.Unlock() }()
	return change()
}

func (s globalConfigStore) mutate(
	change func(configDocument) (bool, error),
) (bool, error) {
	changed := false
	err := s.withLock(func() error {
		data, err := readGlobalData(s.path)
		if err != nil {
			return err
		}
		document, err := parseConfigDocument(data)
		if err != nil {
			return fmt.Errorf("failed to read config %s: %w", s.path, err)
		}
		changed, err = change(document)
		if err != nil || !changed {
			return err
		}
		encoded, err := toml.Marshal(document)
		if err != nil {
			return fmt.Errorf("encode config: %w", err)
		}
		return writeConfigFile(s.path, 0o600, encoded)
	})
	return changed && err == nil, err
}

// LoadTrustedMergeDrivers reads import policy exclusively from the global file.
func LoadTrustedMergeDrivers() ([]string, error) {
	current, err := readGlobalViper(filepath.Join(getConfigDir(), configName+"."+configType))
	if err != nil {
		return nil, err
	}
	const key = "pull_request.trusted_merge_drivers"
	if parent := current.Get("pull_request"); parent != nil {
		if _, ok := parent.(map[string]any); !ok {
			return nil, fmt.Errorf("pull_request must be a table")
		}
	}
	switch entries := current.Get(key).(type) {
	case nil:
		return nil, nil
	case []any:
		var names []string
		for _, entry := range entries {
			name, ok := entry.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be an array of strings", key)
			}
			names = append(names, name)
		}
		return names, nil
	default:
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
}

func readGlobalViper(path string) (*viper.Viper, error) {
	current := viper.New()
	_, err := readGlobalInto(current, path, nil)
	return current, err
}

func readGlobalInto(
	target *viper.Viper,
	path string,
	expandPath func(string) (string, error),
) (unknown []string, err error) {
	data, err := readGlobalData(path)
	if err != nil {
		return nil, err
	}
	unknown, err = loadGlobalSettings(target, data, expandPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config %s: %w", path, err)
	}
	return unknown, nil
}

// writeConfigFile replaces a config file atomically. It follows a symlink to
// its target and keeps an existing file's permissions; mode applies to a new
// file.
func writeConfigFile(path string, mode os.FileMode, contents []byte) error {
	targetPath, err := configWriteTarget(path)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(targetPath); statErr == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("stat config: %w", statErr)
	}
	temp, err := os.CreateTemp(filepath.Dir(targetPath), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create config temporary file: %w", err)
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if _, err := temp.Write(contents); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return fmt.Errorf("set config permissions: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync config: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close config: %w", err)
	}
	beforeConfigPublish(tempPath, targetPath)
	if err := os.Rename(tempPath, targetPath); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

func configWriteTarget(path string) (string, error) {
	targetPath := filepath.Clean(path)
	seen := make(map[string]struct{})
	for {
		if _, ok := seen[targetPath]; ok {
			return "", fmt.Errorf("resolve config symlink: cycle at %s", targetPath)
		}
		seen[targetPath] = struct{}{}
		info, err := os.Lstat(targetPath)
		if err != nil {
			if os.IsNotExist(err) {
				return targetPath, nil
			}
			return "", fmt.Errorf("inspect config path: %w", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return targetPath, nil
		}
		linkTarget, err := os.Readlink(targetPath)
		if err != nil {
			return "", fmt.Errorf("read config symlink: %w", err)
		}
		if !filepath.IsAbs(linkTarget) {
			linkTarget = filepath.Join(filepath.Dir(targetPath), linkTarget)
		}
		targetPath = filepath.Clean(linkTarget)
	}
}
