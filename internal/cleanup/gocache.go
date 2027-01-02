package cleanup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kwt/internal/lifecycle"
)

// GoCacheStatus describes the current Go build cache size, trimpath setting,
// and whether a size-limit clean would run or be skipped.
type GoCacheStatus struct {
	CacheDir       string `json:"cache_dir"`
	SizeBytes      int64  `json:"size_bytes"`
	MaxBytes       int64  `json:"max_bytes,omitempty"`
	Exceeded       bool   `json:"exceeded,omitempty"`
	TrimpathActive bool   `json:"trimpath_active"`
	GoBuildRunning bool   `json:"go_build_running,omitempty"`
	Action         string `json:"action,omitempty"` // "within_limit", "would_clean", "cleaned", "skipped", "failed"
	Reason         string `json:"reason,omitempty"`
	Warning        string `json:"warning,omitempty"`
	Error          string `json:"error,omitempty"`
}

// GoEnvInfo reports GOCACHE and whether -trimpath is enabled in GOFLAGS.
type GoEnvInfo struct {
	GoCache        string
	GoFlags        string
	GoFlagsSource  string // "env", "goenv", or ""
	TrimpathActive bool
}

// InspectGoEnv queries GOCACHE and GOFLAGS without letting inherited or
// persisted GOFLAGS (such as -u or -json) mutate Go's env file or corrupt the
// output, then checks whether -trimpath is active.
func InspectGoEnv(ctx context.Context) (GoEnvInfo, error) {
	// Clear GOFLAGS on the read-only `go env -json` invocation so persisted or
	// inherited flags like `-u` cannot erase settings or alter output format.
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOCACHE", "GOENV")
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, "GOFLAGS") {
			continue
		}
		env = append(env, entry)
	}
	// Set GOFLAGS to a single space (non-empty, zero flags) so Go does not
	// fall back to a persisted GOFLAGS (such as `-u` or `-json`) in GOENV,
	// while still honoring persisted GOCACHE and reporting GOENV.
	cmd.Env = append(env, "GOFLAGS= ")
	out, err := cmd.Output()
	if err != nil {
		return GoEnvInfo{}, fmt.Errorf("run go env -json: %w", err)
	}
	var parsed struct {
		GoCache string `json:"GOCACHE"`
		GoEnv   string `json:"GOENV"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return GoEnvInfo{}, fmt.Errorf("decode go env -json: %w", err)
	}
	goCache, err := resolveGoCacheRoot(strings.TrimSpace(parsed.GoCache))
	if err != nil {
		return GoEnvInfo{}, err
	}
	goFlags, goFlagsSource := resolveEffectiveGoFlags(parsed.GoEnv)
	return GoEnvInfo{
		GoCache:        goCache,
		GoFlags:        strings.TrimSpace(goFlags),
		GoFlagsSource:  goFlagsSource,
		TrimpathActive: HasTrimpathFlag(goFlags),
	}, nil
}

// resolveGoCacheRoot resolves a symbolic-link GOCACHE root to its underlying
// directory so size measurement and cleanup operate on the real cache root
// consistently, while still rejecting non-directory targets.
func resolveGoCacheRoot(raw string) (string, error) {
	if raw == "" || strings.EqualFold(raw, "off") {
		return raw, nil
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Clean(raw), nil
		}
		return "", fmt.Errorf("resolve GOCACHE %s: %w", raw, err)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return resolved, nil
		}
		return "", fmt.Errorf("stat GOCACHE %s: %w", resolved, statErr)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("GOCACHE %s is not a directory", resolved)
	}
	return resolved, nil
}

// resolveEffectiveGoFlags returns GOFLAGS from the process environment if
// non-empty (matching Go's own precedence, where empty GOFLAGS="" falls back
// to GOENV while whitespace-only overrides), otherwise reads any persisted
// GOFLAGS entry from the go env file without invoking `go env` with GOFLAGS
// active.
func resolveEffectiveGoFlags(goEnvPath string) (string, string) {
	if v, ok := os.LookupEnv("GOFLAGS"); ok && v != "" {
		return v, "env"
	}
	goEnvPath = strings.TrimSpace(goEnvPath)
	if goEnvPath == "" || strings.EqualFold(goEnvPath, "off") {
		return "", ""
	}
	f, err := os.Open(goEnvPath)
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if val, ok := strings.CutPrefix(line, "GOFLAGS="); ok {
			if unquoted, uErr := strconv.Unquote(val); uErr == nil {
				return unquoted, "goenv"
			}
			return val, "goenv"
		}
	}
	return "", ""
}

// HasTrimpathFlag reports whether GOFLAGS enables -trimpath (and does not
// override it later with -trimpath=false).
func HasTrimpathFlag(goflags string) bool {
	active := false
	for token := range strings.FieldsSeq(goflags) {
		switch token {
		case "-trimpath", "--trimpath", "-trimpath=true", "--trimpath=true", "-trimpath=1":
			active = true
		case "-trimpath=false", "--trimpath=false", "-trimpath=0":
			active = false
		}
	}
	return active
}

// CheckAndCleanGoCache inspects the Go build cache against maxBytes. When the
// cache exceeds maxBytes and no Go build/compile/test process is running, it
// previews (dryRun=true) or executes `go clean -cache` pinned to the measured
// GOCACHE with GOFLAGS and GOENV isolated so inherited/persisted flags (such as
// -modcache or -n) can never widen or silently skip the clean.
//
// Note: an independently started Go build launched after the pre-clean check
// can still race with `go clean -cache`, which may interrupt that build without
// permanently corrupting the cache.
func CheckAndCleanGoCache(
	ctx context.Context,
	maxBytes int64,
	dryRun bool,
	isBuildRunning func(context.Context) (bool, error),
	runClean func(context.Context, string) error,
) (GoCacheStatus, error) {
	envInfo, err := InspectGoEnv(ctx)
	if err != nil {
		return GoCacheStatus{}, err
	}
	status := GoCacheStatus{
		CacheDir:       envInfo.GoCache,
		MaxBytes:       maxBytes,
		TrimpathActive: envInfo.TrimpathActive,
	}
	if envInfo.GoCache == "" || envInfo.GoCache == "off" {
		status.Action = "skipped"
		status.Reason = "gocache_disabled"
		return status, nil
	}
	sizeBytes, _, err := lifecycle.MeasureDirSize(ctx, envInfo.GoCache)
	if err != nil && !os.IsNotExist(err) {
		return status, fmt.Errorf("measure GOCACHE %s: %w", envInfo.GoCache, err)
	}
	status.SizeBytes = sizeBytes
	if maxBytes > 0 && sizeBytes <= maxBytes {
		status.Action = "within_limit"
		return status, nil
	}
	status.Exceeded = maxBytes > 0

	if isBuildRunning == nil {
		isBuildRunning = IsGoBuildRunning
	}
	running, checkErr := isBuildRunning(ctx)
	if checkErr != nil {
		status.Action = "skipped"
		status.Reason = "process_check_failed"
		status.Error = checkErr.Error()
		return status, nil
	}
	if running {
		status.GoBuildRunning = true
		status.Action = "skipped"
		status.Reason = "go_build_running"
		return status, nil
	}

	status.Warning = "Clearing the Go build cache makes the next build in every worktree slower."
	if dryRun {
		status.Action = "would_clean"
		return status, nil
	}

	// Recheck immediately before executing `go clean -cache`.
	if running, checkErr = isBuildRunning(ctx); checkErr != nil {
		status.Action = "skipped"
		status.Reason = "process_check_failed"
		status.Error = checkErr.Error()
		return status, nil
	} else if running {
		status.GoBuildRunning = true
		status.Action = "skipped"
		status.Reason = "go_build_running"
		return status, nil
	}

	if runClean == nil {
		runClean = defaultRunGoCleanCache
	}
	if err := runClean(ctx, envInfo.GoCache); err != nil {
		status.Action = "failed"
		status.Reason = "clean_failed"
		status.Error = err.Error()
		return status, err
	}
	status.Action = "cleaned"
	return status, nil
}

// defaultRunGoCleanCache pins GOCACHE to cacheDir and clears GOFLAGS/GOENV so
// neither inherited nor persisted `go env -w` flags (like -modcache or -n) can
// delete the module cache or turn the clean into a no-op.
func defaultRunGoCleanCache(ctx context.Context, cacheDir string) error {
	cmd := exec.CommandContext(ctx, "go", "clean", "-cache")
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(name, "GOCACHE") || strings.EqualFold(name, "GOFLAGS") || strings.EqualFold(name, "GOENV")) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "GOCACHE="+cacheDir, "GOFLAGS=", "GOENV=off")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go clean -cache: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var goBuildProcessNames = []string{
	"go", "compile", "link", "cgo", "asm", "vet", "golangci-lint", "custom-gcl",
}

// IsGoBuildRunning reports whether a Go compiler, linker, or build/test tool
// appears to be running on this machine right now. It fails closed when a live
// non-zombie process owned by the current user cannot have its name inspected.
func IsGoBuildRunning(ctx context.Context) (bool, error) {
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return false, fmt.Errorf("inspect running processes for Go builds: %w", err)
	}
	currentUser, err := user.Current()
	if err != nil {
		return false, fmt.Errorf("resolve current user for Go build check: %w", err)
	}
	selfPID := int32(os.Getpid())
	for _, p := range procs {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if p.Pid == selfPID {
			continue
		}
		name, nameErr := p.NameWithContext(ctx)
		if nameErr != nil {
			// Process may have exited concurrently; only ignore if confirmed
			// not running or zombie, otherwise fail closed when owned by (or
			// unresolvable for) the current user.
			alive, aliveErr := p.IsRunningWithContext(ctx)
			if aliveErr != nil {
				if isProcessExitedErr(aliveErr) {
					continue
				}
				return true, nil
			}
			if !alive {
				continue
			}
			if statuses, sErr := p.StatusWithContext(ctx); sErr == nil && slices.Contains(statuses, process.Zombie) {
				continue
			}
			if ownedOrUnknownByCurrentUser(ctx, p, currentUser) {
				return true, nil
			}
			continue
		}
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(name), ".exe"))
		if !slices.Contains(goBuildProcessNames, base) {
			continue
		}
		if base == "go" {
			cmdline, cmdErr := p.CmdlineSliceWithContext(ctx)
			if cmdErr == nil && len(cmdline) >= 2 {
				sub := cmdline[1]
				if sub == "env" || sub == "version" || sub == "doc" || sub == "help" {
					continue
				}
			}
		}
		return true, nil
	}
	return false, nil
}

func isProcessExitedErr(err error) bool {
	return errors.Is(err, process.ErrorProcessNotRunning) || errors.Is(err, os.ErrNotExist)
}

func ownedOrUnknownByCurrentUser(ctx context.Context, p *process.Process, account *user.User) bool {
	if runtime.GOOS != "windows" {
		uids, err := p.UidsWithContext(ctx)
		if err == nil && len(uids) > 1 {
			return strconv.FormatUint(uint64(uids[1]), 10) == account.Uid
		}
		if err != nil && isProcessExitedErr(err) {
			return false
		}
	}
	username, err := p.UsernameWithContext(ctx)
	if err == nil {
		return username == account.Username
	}
	return !isProcessExitedErr(err)
}
