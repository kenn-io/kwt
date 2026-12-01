package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTargetConfigTrust(t *testing.T) {
	home := t.TempDir()
	storePath := TrustStorePath(home)

	t.Run("no config", func(t *testing.T) {
		if got := TargetConfigTrust(storePath, t.TempDir()); got != ConfigTrustNone {
			t.Fatalf("TargetConfigTrust() = %q, want none", got)
		}
	})

	t.Run("untrusted then trusted then edited", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ".kwt.toml")
		if err := os.WriteFile(path, []byte("setup_commands = [\"true\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := TargetConfigTrust(storePath, dir); got != ConfigUntrusted {
			t.Fatalf("before trust: got %q, want %q", got, ConfigUntrusted)
		}
		if _, err := TrustTargetConfig(storePath, dir, nil); err != nil {
			t.Fatalf("TrustTargetConfig() error = %v", err)
		}
		if got := TargetConfigTrust(storePath, dir); got != ConfigTrusted {
			t.Fatalf("after trust: got %q, want %q", got, ConfigTrusted)
		}
		if err := os.WriteFile(path, []byte("setup_commands = [\"false\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := TargetConfigTrust(storePath, dir); got != ConfigUntrusted {
			t.Fatalf("after edit: got %q, want %q", got, ConfigUntrusted)
		}
	})

	t.Run("symlinked config", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks need privileges on Windows")
		}
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "shared.toml")
		if err := os.WriteFile(target, []byte("[naming]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, ".kwt.toml")); err != nil {
			t.Fatal(err)
		}
		if got := TargetConfigTrust(storePath, dir); got != ConfigUnsafe {
			t.Fatalf("TargetConfigTrust() = %q, want %q", got, ConfigUnsafe)
		}
		if _, err := TrustTargetConfig(storePath, dir, nil); err == nil {
			t.Fatal("TrustTargetConfig() trusted a symlinked config")
		}
	})
}

// A trusted status must mean the target loader actually applies the file.
func TestTargetConfigTrustMatchesLoader(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, ".kwt.toml"),
		[]byte("[layouts]\ndefault = \"review\"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if layout, err := LoadRepoLayoutDefault(dir, false); err != nil || layout != "" {
		t.Fatalf("untrusted load = (%q, %v), want ignored", layout, err)
	}
	if _, err := TrustTargetConfig(DefaultTrustStorePath(), dir, nil); err != nil {
		t.Fatal(err)
	}
	if got := TargetConfigTrust(DefaultTrustStorePath(), dir); got != ConfigTrusted {
		t.Fatalf("TargetConfigTrust() = %q, want trusted", got)
	}
	if layout, err := LoadRepoLayoutDefault(dir, false); err != nil || layout != "review" {
		t.Fatalf("trusted load = (%q, %v), want review", layout, err)
	}
}

func TestTrustTargetConfigAcceptsFilePath(t *testing.T) {
	storePath := TrustStorePath(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, ".kwt.toml")
	if err := os.WriteFile(path, []byte("[naming]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trusted, err := TrustTargetConfig(storePath, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !trusted {
		t.Fatal("TrustTargetConfig() = false without a prompt")
	}
	if got := TargetConfigTrust(storePath, dir); got != ConfigTrusted {
		t.Fatalf("TargetConfigTrust() = %q, want trusted", got)
	}
}

func TestTrustTargetConfigDeclined(t *testing.T) {
	storePath := TrustStorePath(t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".kwt.toml"), []byte("[naming]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trusted, err := TrustTargetConfig(storePath, dir, declinePrompter{})
	if err != nil || trusted {
		t.Fatalf("TrustTargetConfig() = (%v, %v), want declined", trusted, err)
	}
	if got := TargetConfigTrust(storePath, dir); got != ConfigUntrusted {
		t.Fatalf("TargetConfigTrust() = %q, want untrusted", got)
	}
}

func TestTrustTargetConfigMissing(t *testing.T) {
	if _, err := TrustTargetConfig(TrustStorePath(t.TempDir()), t.TempDir(), nil); err == nil {
		t.Fatal("TrustTargetConfig() succeeded without a .kwt.toml")
	}
}

type declinePrompter struct{}

func (declinePrompter) PromptTrust(string, []byte) (bool, error) { return false, nil }
