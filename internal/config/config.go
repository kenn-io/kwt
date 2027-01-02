// Package config provides configuration management for the kwt application.
package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	worktreetemplate "go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

const (
	configName      = "config"
	configType      = "toml"
	localConfigName = ".kwt"

	cwdLocalNamingTemplateMarker = "kwt.internal.cwd_local_naming_template"
	cwdLocalNamingSanitizeMarker = "kwt.internal.cwd_local_naming_sanitize"

	// DefaultNamingTemplate is the starter naming template used for new global configs.
	DefaultNamingTemplate = "{{.FullPath}}/{{.Branch}}"

	// encodedEmptyList is an empty registry as an older kwt could store it.
	encodedEmptyList = "[]"

	legacyDefaultNamingTemplate = "{{.Host}}/{{.Owner}}/{{.Repository}}/{{.Branch}}"
)

func defaultAgents() map[string]string {
	return map[string]string{
		"codex":   "codex",
		"claude":  "claude",
		"roborev": "roborev tui",
	}
}

func applyGlobalDefaults(target *viper.Viper) {
	target.SetDefault("workspace.backend", "tmux")
	target.SetDefault("daemon.idle_timeout", 2*time.Hour)
	target.SetDefault("daemon.auto_restart", "newer")
	target.SetDefault("daemon.replacement_grace", 5*time.Minute)
	target.SetDefault("ssh.idle_timeout", time.Hour)
	target.SetDefault("cd.launch_shell", true)
	target.SetDefault("worktree.basedir", "~/.kwt/worktrees")
	target.SetDefault("worktree.auto_mkdir", true)
	target.SetDefault("finder.preview", true)
	target.SetDefault("ui.icons", true)
	target.SetDefault("ui.tilde_home", true)
	target.SetDefault("naming.template", DefaultNamingTemplate)
	target.SetDefault(sanitizeCharsKey, map[string]string{
		"/": "-",
		":": "-",
	})
	target.SetDefault(agentsKey, defaultAgents())
	target.SetDefault("layouts.auto_launch_on_add", true)
}

// CanonicalHome returns the absolute, symlink-resolved kwt home. Init must
// create the directory before callers canonicalize it.
func CanonicalHome() (string, error) {
	abs, err := filepath.Abs(getConfigDir())
	if err != nil {
		return "", fmt.Errorf("resolve kwt home: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("canonicalize kwt home: %w", err)
	}
	return filepath.Clean(resolved), nil
}

// EnsureHome creates kwt home when it is missing and returns its canonical
// path, for commands that run before any configuration is written.
func EnsureHome() (string, error) {
	if err := os.MkdirAll(getConfigDir(), 0o755); err != nil {
		return "", fmt.Errorf("create kwt home: %w", err)
	}
	return CanonicalHome()
}

// getConfigDir returns the configuration directory path.
func getConfigDir() string {
	return utils.KWTHome()
}

// LocalConfigDir returns the folder whose .kwt.toml applies in dir: the root of
// the checkout that contains dir, or dir itself outside a checkout. A bare
// repository does not belong to a checkout around it.
func LocalConfigDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	current, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return dir
	}
	for {
		exists := func(name string) bool {
			_, err := os.Lstat(filepath.Join(current, name))
			return err == nil
		}
		if exists(".git") {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current || exists("HEAD") && exists("objects") {
			return dir
		}
		current = parent
	}
}

// getLocalConfigPath returns the path to the local config file if it exists.
// Returns empty string if no local config is found.
func getLocalConfigPath() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}

	localConfigPath := filepath.Join(LocalConfigDir(cwd), localConfigName+"."+configType)
	if _, err := os.Stat(localConfigPath); os.IsNotExist(err) {
		return ""
	}

	return localConfigPath
}

// mergeLocalConfig reads the local `.kwt.toml` that applies in CWD and merges it into global viper.
// Local config is treated as untrusted: it is only merged after the trust store confirms
// (absolute path, sha256) match, or the user explicitly grants trust via the prompter.
//
//   - Symlinks and non-regular files (directory / FIFO / socket / device) are skipped with a
//     stderr warning. A symlink could borrow the trust of another repository's file.
//   - If interactive is false (non-TTY), unknown files are skipped with a stderr warning.
//   - On user rejection, the file is skipped (command continues, global config only).
//   - Trust store write failures are non-fatal (merge proceeds with a stderr warning).
//   - fleet.* and daemon.* keys are always ignored because they control
//     machine-level credentials, endpoints, and process authority.
//
// For repository_settings, merging is done by the `repository` field as the key.
func mergeLocalConfig(store *TrustStore, prompter TrustPrompter, interactive bool) error {
	viper.Set(cwdLocalNamingTemplateMarker, false)
	viper.Set(cwdLocalNamingSanitizeMarker, false)
	rawPath := getLocalConfigPath()
	if rawPath == "" {
		return nil
	}

	absPath, err := normalizeTargetConfigPath(rawPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kwt: skipping local config: %v\n", err)
		return nil
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Errorf("read local config %s: %w", absPath, err)
	}
	sum := computeSHA256(data)

	if store == nil {
		store, err = LoadTrustStore(defaultTrustStorePath())
		if err != nil {
			fmt.Fprintf(os.Stderr, "kwt: failed to load trust store (continuing empty): %v\n", err)
			store = &TrustStore{path: defaultTrustStorePath()}
		}
	}

	if !store.IsTrusted(absPath, sum) {
		if !interactive {
			warnf("%s", UntrustedConfigNotice(absPath))
			return nil
		}
		granted, err := prompter.PromptTrust(absPath, data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "kwt: trust prompt failed, skipping local config: %v\n", err)
			return nil
		}
		if !granted {
			fmt.Fprintf(os.Stderr, "kwt: local config %s not trusted, skipping\n", absPath)
			return nil
		}
		if err := store.Add(absPath, sum); err != nil {
			fmt.Fprintf(os.Stderr, "kwt: failed to persist trust decision (continuing): %v\n", err)
		}
	}

	localViper, err := newLocalViper(data)
	if err != nil {
		return fmt.Errorf("parse local config %s: %w", absPath, err)
	}
	if err := resolveTargetLocalPaths(
		localViper,
		filepath.Dir(absPath),
	); err != nil {
		return fmt.Errorf("resolve local config paths %s: %w", absPath, err)
	}
	viper.Set(
		cwdLocalNamingTemplateMarker,
		localViper.IsSet("naming.template"),
	)
	viper.Set(
		cwdLocalNamingSanitizeMarker,
		localViper.IsSet("naming.sanitize_chars"),
	)

	for _, key := range localViper.AllKeys() {
		switch {
		case key == "repository_settings":
			mergeRepositorySettings(localViper)
		case key == "projects" || key == "workspaces" || strings.HasPrefix(key, "workspaces."):
			continue
		case key == "pull_request" || strings.HasPrefix(key, "pull_request."):
			fmt.Fprintf(os.Stderr, "kwt: ignoring %q in %s: pull request settings are global-only\n", key, absPath)
		case key == "workspace" || strings.HasPrefix(key, "workspace."):
			continue
		case key == "fleet" || strings.HasPrefix(key, "fleet."):
			// Sync settings decide where bearer tokens are read from and
			// which hub they are sent to; accepting them from a repo-local
			// file would let a repository exfiltrate arbitrary secrets.
			fmt.Fprintf(os.Stderr, "kwt: ignoring %q in %s: sync settings are global-only\n", key, absPath)
		case key == "daemon" || strings.HasPrefix(key, "daemon."):
			fmt.Fprintf(os.Stderr, "kwt: ignoring %q in %s: daemon settings are global-only\n", key, absPath)
		case key == "ssh" || strings.HasPrefix(key, "ssh."):
			fmt.Fprintf(os.Stderr, "kwt: ignoring %q in %s: SSH settings are global-only\n", key, absPath)
		default:
			viper.Set(key, localSetting(viper.GetViper(), localViper, key))
		}
	}

	return nil
}

// mergeRepositorySettings merges repository_settings from local config into global config.
// Only the first entry that matches a repository applies, so the order is: global
// entries that name one repository, then local entries, then global patterns. A
// user can thus override a trusted project, and a general rule cannot disable
// one. A global entry with the same "repository" as a local one is dropped.
func mergeRepositorySettings(localViper *viper.Viper) {
	mergeRepositorySettingsInto(viper.GetViper(), localViper)
}

func mergeRepositorySettingsInto(targetViper, localViper *viper.Viper) {
	var globalSettings, localSettings []models.RepositorySetting

	if err := targetViper.UnmarshalKey("repository_settings", &globalSettings); err != nil {
		globalSettings = nil
	}

	if err := localViper.UnmarshalKey("repository_settings", &localSettings); err != nil {
		return
	}

	var exact, patterns []models.RepositorySetting
	overridden := make(map[string]bool, len(localSettings))
	for _, ls := range localSettings {
		overridden[repositorySettingMergeKey(ls.Repository)] = true
	}
	for _, gs := range globalSettings {
		switch {
		case overridden[repositorySettingMergeKey(gs.Repository)]:
		case strings.ContainsAny(gs.Repository, "*?["):
			patterns = append(patterns, gs)
		default:
			exact = append(exact, gs)
		}
	}

	targetViper.Set("repository_settings", slices.Concat(exact, localSettings, patterns))
}

func repositorySettingMergeKey(repository string) string {
	repository = strings.TrimSpace(repository)
	if repository == "" || strings.ContainsAny(repository, "*?[") {
		return repository
	}
	expanded, err := utils.ExpandPath(repository)
	if err != nil {
		return filepath.Clean(repository)
	}
	return utils.CanonicalPath(expanded)
}

var unknownSettings []string

// WarnUnknownSettings prints one warning on stderr about the keys that Init
// found in the global config file and kwt does not know.
func WarnUnknownSettings() {
	if len(unknownSettings) > 0 {
		path := filepath.Join(getConfigDir(), configName+"."+configType)
		fmt.Fprintf(os.Stderr, "kwt: ignoring unknown settings in %s: %s\n", path, strings.Join(unknownSettings, ", "))
	}
}

// Init loads the global configuration. It never writes config.toml: defaults
// apply in memory, and a missing file reads as the starter config.
func Init() error {
	configDir := getConfigDir()
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	applyGlobalDefaults(viper.GetViper())
	var err error
	unknownSettings, err = readGlobalInto(viper.GetViper(), filepath.Join(configDir, configName+"."+configType))
	return err
}

func defaultConfigTOML() string {
	return fmt.Sprintf(`[daemon]
idle_timeout = "2h"
auto_restart = "newer"
replacement_grace = "5m"

[ssh]
idle_timeout = "1h"

[worktree]
basedir = "~/.kwt/worktrees"
auto_mkdir = true

[cd]
launch_shell = true

[finder]
preview = true

[ui]
icons = true
tilde_home = true

[naming]
template = "%s"

[naming.sanitize_chars]
"/" = "-"
":" = "-"

[agents]
codex = "codex"
claude = "claude"
roborev = "roborev tui"

[layouts]
auto_launch_on_add = true

[[layouts.presets]]
name = "quad"
arrange = "even-horizontal"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]

[[layouts.presets]]
name = "grid"
arrange = "tiled"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]

[[layouts.presets]]
name = "focus"
arrange = "main-vertical"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]

[[layouts.presets]]
name = "stack"
arrange = "even-vertical"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]
`, DefaultNamingTemplate)
}

// MergeCwdLocal merges the trust-gated cwd `.kwt.toml` into the global config.
// It is called explicitly by commands that operate on the current repository
// (via the root PersistentPreRunE); global/cross-project commands such as
// `open` skip it so a caller's cwd config never leaks into another worktree.
func MergeCwdLocal() error {
	if err := mergeLocalConfig(nil, newStdioPrompter(), isStdinInteractive()); err != nil {
		return fmt.Errorf("failed to merge local config: %w", err)
	}
	return nil
}

// Warnings receives messages about repository configuration that kwt skipped.
// Nil means stderr. The dashboard replaces it, because stderr would overwrite
// its screen.
var Warnings io.Writer

func warnf(format string, args ...any) {
	out := Warnings
	if out == nil {
		out = os.Stderr
	}
	_, _ = fmt.Fprintf(out, "kwt: %s\n", utils.PrintableText(fmt.Sprintf(format, args...)))
}

// UntrustedConfigNotice says that kwt skipped the config at path and how to
// make it apply.
func UntrustedConfigNotice(path string) string {
	return fmt.Sprintf("skipping untrusted config %s; run kwt config trust there to use it", utils.Printable(path))
}

// LoadRepoLayoutDefault reads <repoRoot>/.kwt.toml (trust-gated, in isolation)
// and returns its layouts.default. Returns "" when the file is absent,
// untrusted in a non-interactive session, declined, a symlink or not a regular
// file, or has no default. It does not touch the global viper singleton, so it
// is safe for cross-project use by `open`.
func LoadRepoLayoutDefault(repoRoot string, interactive bool) (string, error) {
	path := filepath.Join(repoRoot, localConfigName+"."+configType)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}

	absPath, err := normalizeTargetConfigPath(path)
	if err != nil {
		warnf("skipping target config: %v", err)
		return "", nil
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", fmt.Errorf("read target config %s: %w", absPath, err)
	}
	sum := computeSHA256(data)

	store, err := LoadTrustStore(defaultTrustStorePath())
	if err != nil {
		warnf("failed to load trust store (continuing empty): %v", err)
		store = &TrustStore{path: defaultTrustStorePath()}
	}
	if !store.IsTrusted(absPath, sum) {
		if !interactive {
			warnf("%s", UntrustedConfigNotice(absPath))
			return "", nil
		}
		granted, err := newStdioPrompter().PromptTrust(absPath, data)
		if err != nil {
			warnf("trust prompt failed, skipping target config: %v", err)
			return "", nil
		}
		if !granted {
			return "", nil
		}
		if err := store.Add(absPath, sum); err != nil {
			warnf("failed to persist trust decision (continuing): %v", err)
		}
	}

	lv, err := newLocalViper(data)
	if err != nil {
		return "", fmt.Errorf("parse target config %s: %w", absPath, err)
	}
	return lv.GetString("layouts.default"), nil
}

// LoadForTarget returns global configuration merged with the selected
// repository's trust-gated local configuration. It never consults the
// caller's working directory and does not prompt when interactive is false.
func LoadForTarget(repoRoot string, interactive bool) (*models.Config, error) {
	return loadForTarget(viper.AllSettings(), repoRoot, interactive)
}

// LoadForTargetFrom returns the provided effective configuration merged with
// the selected repository's trust-gated local configuration. Long-lived
// clients use it after refreshing global configuration outside the process-
// global Viper instance.
func LoadForTargetFrom(
	base *models.Config,
	repoRoot string,
	interactive bool,
) (*models.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("base configuration is required")
	}
	if raw := base.Worktree.UnsetBaseDir; raw != "" {
		// Expand it again, so that the merged config also records it as unset.
		copied := *base
		copied.Worktree.BaseDir = raw
		base = &copied
	}
	settings := make(map[string]any)
	if err := mapstructure.Decode(base, &settings); err != nil {
		return nil, fmt.Errorf("encode base config: %w", err)
	}
	return loadForTarget(settings, repoRoot, interactive)
}

func loadForTarget(
	settings map[string]any,
	repoRoot string,
	interactive bool,
) (*models.Config, error) {
	target := viper.New()
	if err := loadSettings(target, settings); err != nil {
		return nil, fmt.Errorf("copy global config: %w", err)
	}
	repositoryLocalTemplate := false
	repositoryLocalSanitizeChars := false

	path := filepath.Join(repoRoot, localConfigName+"."+configType)
	if _, err := os.Lstat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("stat target config %s: %w", path, err)
		}
	} else {
		absPath, normalizeErr := normalizeTargetConfigPath(path)
		if normalizeErr != nil {
			warnf("skipping target config: %v", normalizeErr)
		} else {
			data, readErr := os.ReadFile(absPath)
			if readErr != nil {
				return nil, fmt.Errorf("read target config %s: %w", absPath, readErr)
			}
			store, storeErr := LoadTrustStore(defaultTrustStorePath())
			if storeErr != nil {
				warnf("failed to load trust store (continuing empty): %v", storeErr)
				store = &TrustStore{path: defaultTrustStorePath()}
			}
			trusted := store.IsTrusted(absPath, computeSHA256(data))
			if !trusted && interactive {
				trusted, storeErr = newStdioPrompter().PromptTrust(absPath, data)
				if storeErr != nil {
					warnf("trust prompt failed, skipping target config: %v", storeErr)
					trusted = false
				} else if trusted {
					if storeErr = store.Add(absPath, computeSHA256(data)); storeErr != nil {
						warnf("failed to persist trust decision (continuing): %v", storeErr)
					}
				}
			}
			if !trusted {
				warnf("%s", UntrustedConfigNotice(absPath))
			} else {
				local, parseErr := newLocalViper(data)
				if parseErr != nil {
					return nil, fmt.Errorf("parse target config %s: %w", absPath, parseErr)
				}
				if pathErr := resolveTargetLocalPaths(local, repoRoot); pathErr != nil {
					return nil, fmt.Errorf("resolve target config paths %s: %w", absPath, pathErr)
				}
				repositoryLocalTemplate = local.IsSet("naming.template")
				repositoryLocalSanitizeChars = local.IsSet(
					"naming.sanitize_chars",
				)
				for _, key := range local.AllKeys() {
					switch {
					case key == "repository_settings":
						mergeRepositorySettingsInto(target, local)
					case key == "projects" || key == "workspaces" || strings.HasPrefix(key, "workspaces."),
						key == "workspace" || strings.HasPrefix(key, "workspace."),
						key == "fleet" || strings.HasPrefix(key, "fleet."),
						key == "daemon" || strings.HasPrefix(key, "daemon."),
						key == "ssh" || strings.HasPrefix(key, "ssh."):
						continue
					default:
						target.Set(key, localSetting(target, local, key))
					}
				}
			}
		}
	}

	var cfg models.Config
	if err := target.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal target config: %w", err)
	}
	if err := expandConfigPaths(&cfg); err != nil {
		return nil, err
	}
	cfg.Naming.TemplateRepositoryLocal = repositoryLocalTemplate
	cfg.Naming.SanitizeCharsRepositoryLocal =
		repositoryLocalSanitizeChars
	return &cfg, nil
}

// normalizeTargetConfigPath returns a canonical lexical path for a target
// repository's config while rejecting a final-component symlink. Keeping the
// lexical filename, rather than resolving it to another repository's config,
// prevents one repository from reusing another repository's trust entry.
func normalizeTargetConfigPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("abs path %s: %w", path, err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("resolve parent symlinks %s: %w", abs, err)
	}
	lexicalPath := filepath.Join(parent, filepath.Base(abs))
	info, err := os.Lstat(lexicalPath)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", lexicalPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s is a symlink", errUnsafeRepositoryConfig, lexicalPath)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf(
			"%w: %s is not a regular file (mode %s)",
			errUnsafeRepositoryConfig,
			lexicalPath,
			info.Mode(),
		)
	}
	return lexicalPath, nil
}

func resolveTargetLocalPaths(local *viper.Viper, repoRoot string) error {
	repoRoot = utils.CanonicalPath(repoRoot)
	if local.IsSet("naming.template") {
		// A template that does not parse never renders. Creating a worktree
		// reports it, and other commands keep working.
		hasEnvironmentReference, err :=
			worktreetemplate.LiteralTextHasEnvironmentReference(
				local.GetString("naming.template"),
			)
		if err == nil && hasEnvironmentReference {
			return fmt.Errorf(
				"environment variable references are not allowed in repository-local naming templates",
			)
		}
	}
	for _, replacement := range local.GetStringMapString(
		"naming.sanitize_chars",
	) {
		if targetPathHasEnvironmentReference(replacement) {
			return fmt.Errorf(
				"environment variable references are not allowed in repository-local naming replacements",
			)
		}
	}
	if local.IsSet("worktree.basedir") {
		baseDir := local.GetString("worktree.basedir")
		if strings.TrimSpace(baseDir) == "" {
			return fmt.Errorf("repository-local worktree base directory must not be empty")
		}
		resolved, err := resolveTargetRelativePath(repoRoot, baseDir)
		if err != nil {
			return fmt.Errorf("resolve target worktree base directory: %w", err)
		}
		local.Set("worktree.basedir", resolved)
	}

	var settings []models.RepositorySetting
	if err := local.UnmarshalKey("repository_settings", &settings); err != nil {
		return err
	}
	for i := range settings {
		resolvedRepository, err := resolveTargetRepositorySelector(repoRoot, settings[i].Repository)
		if err != nil {
			return fmt.Errorf("resolve target repository setting %d repository: %w", i, err)
		}
		resolvedBaseDir, err := resolveTargetRelativePath(repoRoot, settings[i].BaseDir)
		if err != nil {
			return fmt.Errorf("resolve target repository setting %d base directory: %w", i, err)
		}
		settings[i].Repository = resolvedRepository
		settings[i].BaseDir = resolvedBaseDir
	}
	if len(settings) > 0 {
		local.Set("repository_settings", settings)
	}
	return nil
}

func resolveTargetRepositorySelector(repoRoot, value string) (string, error) {
	value = strings.TrimSpace(value)
	if targetPathHasEnvironmentReference(value) {
		return "", fmt.Errorf("environment variable references are not allowed in repository-local paths")
	}
	if strings.ContainsAny(value, "*?[") {
		return value, nil
	}
	return resolveTargetRelativePath(repoRoot, value)
}

func resolveTargetRelativePath(repoRoot, value string) (string, error) {
	value = strings.TrimSpace(value)
	if targetPathHasEnvironmentReference(value) {
		return "", fmt.Errorf("environment variable references are not allowed in repository-local paths")
	}
	if value == "" || value == "~" || strings.HasPrefix(value, "~/") {
		return value, nil
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value), nil
	}
	return filepath.Join(repoRoot, value), nil
}

func targetPathHasEnvironmentReference(value string) bool {
	found := false
	_ = os.Expand(value, func(string) string {
		found = true
		return ""
	})
	return found
}

// StdinInteractive reports whether stdin is a terminal (exported for callers
// that gate interactive trust prompts).
func StdinInteractive() bool { return isStdinInteractive() }

// Load loads and returns the current configuration.
func Load() (*models.Config, error) {
	applyGlobalDefaults(viper.GetViper())
	var cfg models.Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	if err := validateDaemonConfig(cfg.Daemon); err != nil {
		return nil, err
	}
	if err := validateSSHConfig(cfg.SSH); err != nil {
		return nil, err
	}

	if err := expandConfigPaths(&cfg); err != nil {
		return nil, err
	}
	cfg.Naming.TemplateRepositoryLocal = viper.GetBool(
		cwdLocalNamingTemplateMarker,
	)
	cfg.Naming.SanitizeCharsRepositoryLocal = viper.GetBool(
		cwdLocalNamingSanitizeMarker,
	)
	return &cfg, nil
}

func validateDaemonConfig(cfg models.DaemonConfig) error {
	if cfg.IdleTimeout < 0 {
		return fmt.Errorf("daemon idle_timeout must not be negative")
	}
	if cfg.ReplacementGrace <= 0 {
		return fmt.Errorf("daemon replacement_grace must be positive")
	}
	switch cfg.AutoRestart {
	case "newer", "never":
		return nil
	default:
		return fmt.Errorf("daemon auto_restart must be newer or never")
	}
}

func validateSSHConfig(cfg models.SSHConfig) error {
	if cfg.IdleTimeout < 0 {
		return fmt.Errorf("ssh idle_timeout must not be negative")
	}
	return nil
}

// ProjectRegistration keeps the raw project value persisted in global TOML
// alongside the independently expanded value used for filesystem inspection.
type ProjectRegistration struct {
	Persisted models.Project
	Effective models.Project
	raw       map[string]any
}

// SamePersistedEntry compares the complete raw project values used as CAS
// tokens. Manually constructed registrations fall back to the known model.
func (p ProjectRegistration) SamePersistedEntry(other ProjectRegistration) bool {
	if p.raw == nil && other.raw == nil {
		return p.Persisted == other.Persisted
	}
	return sameProjectRegistrationRaw(p.raw, other.raw)
}

// ReplacementFingerprint identifies the intended replacement, including all
// unknown settings retained by the guarded registration update.
func (p ProjectRegistration) ReplacementFingerprint(replacement models.Project) (string, error) {
	return (ProjectRegistration{raw: updateRawProject(p.raw, replacement)}).Fingerprint()
}

// GlobalSnapshot is a fresh global-only configuration view. Projects are
// paired by their stable order in the single TOML snapshot.
type GlobalSnapshot struct {
	Config   *models.Config
	Projects []ProjectRegistration
}

// LoadGlobalSnapshot re-reads global configuration without merging a
// repository-local .kwt.toml file.
func LoadGlobalSnapshot() (*GlobalSnapshot, error) {
	return LoadGlobalSnapshotAt(getConfigDir())
}

// LoadGlobalSnapshotAt re-reads global configuration from an explicit kwt
// home. Daemon requests use it to avoid process-global environment state.
func LoadGlobalSnapshotAt(home string) (*GlobalSnapshot, error) {
	return LoadGlobalSnapshotAtWithExpansion(home, utils.ExpandPath)
}

// LoadGlobalSnapshotAtWithExpansion re-reads global configuration while using
// the invoking client's path semantics instead of process-global daemon state.
func LoadGlobalSnapshotAtWithExpansion(
	home string,
	expandPath func(string) (string, error),
) (*GlobalSnapshot, error) {
	return LoadGlobalSnapshotAtWithExpansionContext(context.Background(), home, expandPath)
}

// LoadGlobalSnapshotAtWithExpansionContext re-reads global configuration while
// honoring ctx for bounded filesystem path resolution.
func LoadGlobalSnapshotAtWithExpansionContext(
	ctx context.Context,
	home string,
	expandPath func(string) (string, error),
) (*GlobalSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	configPath := filepath.Join(home, configName+"."+configType)
	data, err := readGlobalData(configPath)
	if err != nil {
		return nil, err
	}
	globalViper := viper.New()
	if _, err := loadGlobalSettings(globalViper, data); err != nil {
		return nil, fmt.Errorf("failed to read config %s: %w", configPath, err)
	}
	applyGlobalDefaults(globalViper)

	var persisted models.Config
	if err := globalViper.Unmarshal(&persisted); err != nil {
		return nil, fmt.Errorf("failed to unmarshal global config: %w", err)
	}
	if err := validateDaemonConfig(persisted.Daemon); err != nil {
		return nil, err
	}
	if err := validateSSHConfig(persisted.SSH); err != nil {
		return nil, err
	}
	effective := persisted
	effective.Projects = slices.Clone(persisted.Projects)
	effective.Workspaces = slices.Clone(persisted.Workspaces)
	effective.RepositorySettings = slices.Clone(persisted.RepositorySettings)
	if err := expandConfigPathsWithContext(ctx, &effective, expandPath); err != nil {
		return nil, err
	}

	projects := make([]ProjectRegistration, len(persisted.Projects))
	document, err := parseConfigDocument(data)
	if err != nil {
		return nil, fmt.Errorf("failed to read config %s: %w", configPath, err)
	}
	rawProjects, err := document.entries("projects")
	if err != nil {
		return nil, err
	}
	if len(rawProjects) != len(projects) {
		return nil, fmt.Errorf(
			"global project representations disagree: %d typed, %d raw",
			len(projects), len(rawProjects),
		)
	}
	for index := range persisted.Projects {
		projects[index] = ProjectRegistration{
			Persisted: persisted.Projects[index],
			Effective: effective.Projects[index],
			raw:       cloneStringMap(rawProjects[index]),
		}
	}
	return &GlobalSnapshot{Config: &effective, Projects: projects}, nil
}

// CompareAndSwapProject replaces or removes exactly one raw persisted project
// entry. Expanded path equality is intentionally not used as a concurrency
// token because it would collapse distinct user edits and symlink spellings.
func CompareAndSwapProject(
	expected ProjectRegistration,
	replacement *models.Project,
) (bool, error) {
	return compareAndSwapProjectAt(getConfigDir(), expected, replacement, true)
}

// CompareAndSwapProjectAt performs the raw-entry project CAS in an explicit
// kwt home. Daemon operations must not depend on process-global KWT_HOME.
func CompareAndSwapProjectAt(
	home string,
	expected ProjectRegistration,
	replacement *models.Project,
) (bool, error) {
	return compareAndSwapProjectAt(home, expected, replacement, false)
}

func compareAndSwapProjectAt(
	home string,
	expected ProjectRegistration,
	replacement *models.Project,
	updateProcessConfig bool,
) (bool, error) {
	var copiedReplacement *models.Project
	if replacement != nil {
		copied := *replacement
		copiedReplacement = &copied
	}
	var projects []map[string]any
	configPath := filepath.Join(home, configName+"."+configType)
	changed, err := (globalConfigStore{path: configPath}).mutate(
		func(document configDocument) (bool, error) {
			var err error
			projects, err = document.entries("projects")
			if err != nil {
				return false, err
			}
			var persisted []models.Project
			if err := mapstructure.WeakDecode(projects, &persisted); err != nil {
				return false, fmt.Errorf("failed to read projects: %w", err)
			}
			match := -1
			matches := 0
			for index := range projects {
				if sameProjectRegistrationRaw(projects[index], expected.raw) {
					match = index
					matches++
				}
			}
			if matches != 1 {
				return false, nil
			}
			if copiedReplacement == nil {
				projects = append(projects[:match], projects[match+1:]...)
			} else {
				for index := range persisted {
					if index != match && sameProjectPath(
						persisted[index].Path,
						copiedReplacement.Path,
					) {
						return false, nil
					}
				}
				projects[match] = updateRawProject(projects[match], *copiedReplacement)
			}
			return true, document.Set("projects", projects)
		},
	)
	if err != nil {
		return false, err
	}
	if changed && updateProcessConfig {
		viper.Set("projects", projects)
	}
	return changed, nil
}

func cloneStringMap(source map[string]any) map[string]any {
	result := make(map[string]any, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

// expandConfigPaths expands all path fields in the configuration.
func expandConfigPaths(cfg *models.Config) error {
	return expandConfigPathsWith(cfg, utils.ExpandPath)
}

func expandConfigPathsWith(
	cfg *models.Config,
	expandPath func(string) (string, error),
) error {
	return expandConfigPathsWithContext(context.Background(), cfg, expandPath)
}

func expandConfigPathsWithContext(
	ctx context.Context,
	cfg *models.Config,
	expandPath func(string) (string, error),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateWorkspaceConfig(cfg.Workspace); err != nil {
		return err
	}
	if expandPath == nil {
		expandPath = utils.ExpandPath
	}
	// Expansion does not join or clean an absolute path, so the text after the
	// root is exactly what the variables produced.
	if root, err := filepath.Abs(string(filepath.Separator)); err == nil {
		expanded, err := expandPath(root + cfg.Worktree.BaseDir)
		if err == nil && strings.TrimSpace(strings.TrimPrefix(expanded, root)) == "" {
			cfg.Worktree.UnsetBaseDir = cfg.Worktree.BaseDir
		}
	}
	expandedPath, err := expandPath(cfg.Worktree.BaseDir)
	if err != nil {
		return fmt.Errorf("failed to expand worktree base dir: %w", err)
	}
	cfg.Worktree.BaseDir = expandedPath

	if cfg.Fleet.TokenFile != "" {
		expandedPath, err = expandPath(cfg.Fleet.TokenFile)
		if err != nil {
			return fmt.Errorf("failed to expand fleet token file: %w", err)
		}
		cfg.Fleet.TokenFile = expandedPath
	}
	if cfg.Fleet.Hub.StorePath != "" {
		expandedPath, err = expandPath(cfg.Fleet.Hub.StorePath)
		if err != nil {
			return fmt.Errorf("failed to expand fleet hub store path: %w", err)
		}
		cfg.Fleet.Hub.StorePath = expandedPath
	}

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	for i := range cfg.RepositorySettings {
		idx := i
		wg.Go(func() {
			repo := cfg.RepositorySettings[idx].Repository
			if glob := strings.IndexAny(repo, "*?["); glob >= 0 {
				// Expand only a leading ~ or variable, up to the last folder before
				// the pattern. ExpandPath would prepend the CWD to relative globs
				// like "**/owner/repo", breaking matching.
				slash := strings.LastIndex(repo[:glob], "/")
				folder := strings.TrimRight(repo[:max(slash, 0)], "/")
				if strings.HasPrefix(folder, "~") || strings.HasPrefix(folder, "$") {
					expanded, expandErr := expandPath(folder)
					if expandErr != nil {
						recordErr(fmt.Errorf("failed to expand repository setting path: %w", expandErr))
						return
					}
					// An unset variable would make the pattern select other
					// repositories, such as the one kwt runs in or "/code/*" for
					// "$ROOT/code/*". Leave such a pattern to match nothing. "./" keeps
					// an absolute path below the working directory, so the results are
					// equal only when the folder is relative.
					below := func(path string) string {
						expandedBelow, _ := expandPath("./" + path)
						return expandedBelow
					}
					unset := false
					os.Expand(folder, func(name string) string {
						unset = unset || below("${"+name+"}") == below("")
						return ""
					})
					if !unset && expanded != below(folder) {
						expanded = strings.TrimSuffix(utils.CanonicalPathBounded(ctx, expanded), string(filepath.Separator))
						cfg.RepositorySettings[idx].Repository = expanded + repo[slash:]
					}
				}
				return
			}
			expanded, expandErr := expandPath(repo)
			if expandErr != nil {
				recordErr(fmt.Errorf("failed to expand repository setting path: %w", expandErr))
				return
			}
			// Resolve symlinks and platform spelling with a time limit so an
			// unresponsive mount cannot stall unrelated commands.
			if resolved, resolveErr := utils.ResolvePathBounded(ctx, expanded); resolveErr == nil && resolved != "" {
				expanded = resolved
			}
			cfg.RepositorySettings[idx].Repository = expanded
		})
	}
	for i := range cfg.Projects {
		idx := i
		path := cfg.Projects[idx].Path
		if path == "" {
			continue
		}
		wg.Go(func() {
			expanded, expandErr := utils.ExpandExistingPathContext(ctx, path, expandPath)
			if expandErr != nil {
				recordErr(fmt.Errorf("failed to expand project path: %w", expandErr))
				return
			}
			if resolved, resolveErr := utils.ResolveSymlinksBounded(ctx, expanded); resolveErr == nil && resolved != "" {
				expanded = resolved
			}
			cfg.Projects[idx].Path = expanded
		})
	}
	for i := range cfg.Workspaces {
		idx := i
		path := cfg.Workspaces[idx].Path
		if path == "" {
			continue
		}
		wg.Go(func() {
			expanded, expandErr := utils.ExpandExistingPathContext(ctx, path, expandPath)
			if expandErr != nil {
				recordErr(fmt.Errorf("failed to expand workspace path: %w", expandErr))
				return
			}
			if resolved, resolveErr := utils.ResolveSymlinksBounded(ctx, expanded); resolveErr == nil && resolved != "" {
				expanded = resolved
			}
			cfg.Workspaces[idx].Path = expanded
		})
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// RegisterProject records a repository in the global project registry.
func RegisterProject(project models.Project) error {
	_, err := RegisterProjectWithIdentity(project)
	return err
}

type RegisteredProjectIdentity struct {
	Project     models.Project
	Fingerprint string
}

// RegisterProjectWithIdentity records a repository and returns the exact
// persisted identity computed before the atomic configuration write commits.
func RegisterProjectWithIdentity(project models.Project) (RegisteredProjectIdentity, error) {
	if strings.TrimSpace(project.Path) == "" {
		return RegisteredProjectIdentity{}, fmt.Errorf("project path required")
	}

	path, err := normalizeProjectPath(project.Path)
	if err != nil {
		return RegisteredProjectIdentity{}, err
	}
	project.Path = path
	if project.Name == "" {
		project.Name = filepath.Base(path)
	}
	if project.Repository == "" {
		project.Repository = path
	}
	project.LastTouched = time.Now().UTC().Format(time.RFC3339)

	var projects []map[string]any
	var registered RegisteredProjectIdentity
	configPath := filepath.Join(getConfigDir(), configName+"."+configType)
	if _, err := (globalConfigStore{path: configPath}).mutate(
		func(document configDocument) (bool, error) {
			var err error
			projects, err = document.entries("projects")
			if err != nil {
				return false, err
			}
			var persisted []models.Project
			if err := mapstructure.WeakDecode(projects, &persisted); err != nil {
				return false, fmt.Errorf("failed to read projects: %w", err)
			}
			updatedIndex, err := registrationToUpdate(persisted, project)
			if err != nil {
				return false, err
			}
			if updatedIndex >= 0 {
				projects[updatedIndex] = updateRawProject(projects[updatedIndex], project)
			} else {
				projects = append(projects, updateRawProject(nil, project))
				updatedIndex = len(projects) - 1
			}
			fingerprint, fingerprintErr := (ProjectRegistration{
				Persisted: project,
				Effective: project,
				raw:       cloneStringMap(projects[updatedIndex]),
			}).Fingerprint()
			if fingerprintErr != nil {
				return false, fingerprintErr
			}
			registered = RegisteredProjectIdentity{Project: project, Fingerprint: fingerprint}
			return true, document.Set("projects", projects)
		},
	); err != nil {
		return RegisteredProjectIdentity{}, err
	}

	viper.Set("projects", projects)
	return registered, nil
}

func updateRawProject(raw map[string]any, project models.Project) map[string]any {
	updated := cloneStringMap(raw)
	updated[spelling(updated, "repository")] = project.Repository
	updated[spelling(updated, "name")] = project.Name
	updated[spelling(updated, "path")] = project.Path
	updated[spelling(updated, "last_touched")] = project.LastTouched
	return updated
}

func normalizeProjectPath(path string) (string, error) {
	expanded, err := utils.ExpandExistingPath(path, utils.ExpandPath)
	if err != nil {
		return "", fmt.Errorf("failed to expand project path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(expanded); err == nil {
		expanded = resolved
	}
	return expanded, nil
}

// registrationToUpdate returns the index of the entry at next's path, or -1 to
// add one. An entry at another path is never reused, even when it names the same
// repository or its folder is missing: that folder may be on an unmounted drive.
func registrationToUpdate(existing []models.Project, next models.Project) (int, error) {
	match := -1
	for i := range existing {
		if !sameProjectPath(existing[i].Path, next.Path) {
			continue
		}
		if match >= 0 {
			return -1, fmt.Errorf(
				"projects %q and %q are both registered at %s; correct or delete one of the entries in the kwt config file",
				existing[match].Name, existing[i].Name, next.Path,
			)
		}
		match = i
	}
	return match, nil
}

func sameProjectPath(existingPath, nextPath string) bool {
	if existingPath == "" || nextPath == "" {
		return false
	}
	existingNormalized, err := normalizeProjectPath(existingPath)
	if err != nil {
		existingNormalized = filepath.Clean(existingPath)
	}
	nextNormalized, err := normalizeProjectPath(nextPath)
	if err != nil {
		nextNormalized = filepath.Clean(nextPath)
	}
	return utils.PathKey(existingNormalized) == utils.PathKey(nextNormalized)
}

// Get returns the current loaded configuration, loading it if necessary.
func Get() *models.Config {
	cfg, err := Load()
	if err != nil {
		// Initialize with viper defaults if config cannot be loaded
		var defaultCfg models.Config
		if err := viper.Unmarshal(&defaultCfg); err != nil {
			return &models.Config{}
		}

		// Apply path expansions to defaults, ignoring errors
		_ = expandConfigPaths(&defaultCfg)
		return &defaultCfg
	}
	return cfg
}

func validateWorkspaceConfig(cfg models.WorkspaceConfig) error {
	switch cfg.Backend {
	case "", models.WorkspaceBackendTmux, models.WorkspaceBackendHerdrCore:
	default:
		return fmt.Errorf("workspace.backend must be tmux or herdr-core")
	}
	if cfg.CoreSocket != "" && !filepath.IsAbs(cfg.CoreSocket) {
		return fmt.Errorf("workspace.core_socket must be absolute")
	}
	if cfg.UsesCore() && cfg.CoreSocket == "" {
		return fmt.Errorf("workspace.core_socket is required for herdr-core")
	}
	return nil
}
