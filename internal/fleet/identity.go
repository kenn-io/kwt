package fleet

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kwt/internal/config"
	repositoryurl "go.kenn.io/kwt/internal/url"
)

var hostIDPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// NormalizeHostID normalizes and validates a fleet host ID.
func NormalizeHostID(raw string) (string, error) {
	hostID := strings.ToLower(strings.TrimSpace(raw))
	if hostID == "" {
		return "", fmt.Errorf("host ID is required")
	}
	if !hostIDPattern.MatchString(hostID) {
		return "", fmt.Errorf("invalid host ID %q", hostID)
	}
	return hostID, nil
}

// DefaultHostID derives a fleet host ID from an injected hostname function.
func DefaultHostID(hostname func() (string, error)) (string, error) {
	name, err := hostname()
	if err != nil {
		return "", err
	}
	return NormalizeHostID(name)
}

// MachineID returns the random ID kept in kwt home, creating it on first use.
// It is empty when kwt home is unusable, because a publish does not need it.
func MachineID() string {
	home, err := config.EnsureHome()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, "machine-id")
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// Another kwt can create the file first, so read back the one that won.
		_ = atomicfile.WriteNew(path, []byte(rand.Text()+"\n"), atomicfile.WithPrivate())
		body, _ = os.ReadFile(path)
	}
	return strings.TrimSpace(string(body))
}

// NormalizeRepositoryIdentity converts a Git remote URL into a stable project identity.
func NormalizeRepositoryIdentity(raw string) (string, error) {
	identity, ok := repositoryurl.CanonicalRepositoryIdentity(raw)
	if !ok {
		return "", fmt.Errorf("repository identity is required")
	}
	return identity, nil
}
