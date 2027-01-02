package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kwt/internal/utils"
)

// ConfigTrust reports how kwt treats a target directory's .kwt.toml.
type ConfigTrust string

const (
	// ConfigTrustNone means the directory has no .kwt.toml, or kwt could not
	// inspect it.
	ConfigTrustNone ConfigTrust = ""
	// ConfigTrusted means kwt loads the file as it is now.
	ConfigTrusted ConfigTrust = "trusted"
	// ConfigUntrusted means kwt ignores the file until someone trusts its
	// current contents.
	ConfigUntrusted ConfigTrust = "untrusted"
	// ConfigUnsafe means the path is a symlink or not a regular file, which
	// kwt always ignores.
	ConfigUnsafe ConfigTrust = "unsafe"
)

// NewStdioTrustPrompter prompts on stdin and writes to stderr.
func NewStdioTrustPrompter() TrustPrompter { return newStdioPrompter() }

// TrustStorePath returns the trust store location inside a kwt home.
func TrustStorePath(home string) string {
	return filepath.Join(home, trustStoreFilename)
}

// DefaultTrustStorePath returns the trust store of the process's kwt home.
func DefaultTrustStorePath() string { return defaultTrustStorePath() }

// TargetConfigTrust reports whether kwt would load dir/.kwt.toml when it
// opens dir as a target. It never prompts or writes.
func TargetConfigTrust(trustStorePath, dir string) ConfigTrust {
	return TargetConfigTrustContext(context.Background(), trustStorePath, dir)
}

// TargetConfigTrustContext is TargetConfigTrust with a bounded filesystem probe
// so an unresponsive mount returns ConfigTrustNone instead of stalling.
func TargetConfigTrustContext(ctx context.Context, trustStorePath, dir string) ConfigTrust {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ConfigTrustNone
	}
	trust, err := utils.RunPathProbeBounded(ctx, dir, "config-trust", func() (ConfigTrust, error) {
		return targetConfigTrustSync(trustStorePath, dir), nil
	})
	if err != nil {
		return ConfigTrustNone
	}
	return trust
}

func targetConfigTrustSync(trustStorePath, dir string) ConfigTrust {
	path := filepath.Join(dir, localConfigName+"."+configType)
	if _, err := os.Lstat(path); err != nil {
		return ConfigTrustNone
	}
	absPath, err := normalizeTargetConfigPath(path)
	if err != nil {
		if errors.Is(err, errUnsafeRepositoryConfig) {
			return ConfigUnsafe
		}
		return ConfigTrustNone
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return ConfigTrustNone
	}
	// kwt continues with an empty store when it cannot read the store, so
	// the file is ignored in that case too.
	store, err := LoadTrustStore(trustStorePath)
	if err != nil || !store.IsTrusted(absPath, computeSHA256(data)) {
		return ConfigUntrusted
	}
	return ConfigTrusted
}

// TrustTargetConfig records trust for the current contents of a target's
// .kwt.toml. path is the target directory or the .kwt.toml itself. With a
// prompter, it shows the file and records trust only if the person agrees;
// it reports whether trust was recorded. It refuses a file that does not parse.
func TrustTargetConfig(
	trustStorePath string,
	path string,
	prompter TrustPrompter,
) (bool, error) {
	name := localConfigName + "." + configType
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, name)
	} else if filepath.Base(path) != name {
		return false, fmt.Errorf("%s is not a directory or a %s file", path, name)
	}
	absPath, err := normalizeTargetConfigPath(path)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", absPath, err)
	}
	if _, err := parseConfigDocument(data); err != nil {
		return false, fmt.Errorf("parse %s: %w", absPath, err)
	}
	if prompter != nil {
		granted, err := prompter.PromptTrust(absPath, data)
		if err != nil || !granted {
			return false, err
		}
	}
	store, err := LoadTrustStore(trustStorePath)
	if err != nil {
		return false, err
	}
	if err := store.Add(absPath, computeSHA256(data)); err != nil {
		return false, err
	}
	return true, nil
}
