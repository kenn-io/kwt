package rex

import (
	"context"
	"fmt"
	"time"
)

const detachCleanupTimeout = 2 * time.Second

func detachBestEffort(ctx context.Context, client *Client, sessionID string) {
	// Detach even if the caller's context was canceled so the server stops
	// streaming events to this connection before it closes.
	detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachCleanupTimeout)
	defer cancel()
	_ = client.Call(detachCtx, "session.detach", map[string]string{"session_id": sessionID}, nil)
}

func attachSession(ctx context.Context, client *Client, sessionID string) error {
	err := client.Call(ctx, "session.attach", map[string]string{"session_id": sessionID}, nil)
	if IsCode(err, "session_not_found") {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	return err
}

func attachForWindow(ctx context.Context, client *Client, sessionID, windowID string) (string, error) {
	if sessionID != "" {
		if err := attachSession(ctx, client, sessionID); err != nil {
			return "", err
		}
		return sessionID, nil
	}
	found, _, err := client.sessionWithWindow(ctx, windowID)
	return found, err
}

// RenameSession sets a Rex session's label.
func RenameSession(ctx context.Context, client *Client, sessionID, label string) error {
	if err := attachSession(ctx, client, sessionID); err != nil {
		return err
	}
	defer detachBestEffort(ctx, client, sessionID)
	err := client.Call(ctx, "session.set_label", map[string]any{
		"session_id": sessionID,
		"label":      label,
	}, nil)
	if IsCode(err, "session_not_found") {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	return err
}

// RenameWindow sets a Rex window's label and returns its owning session ID.
// When sessionID is empty, it scans sessions to find windowID.
func RenameWindow(ctx context.Context, client *Client, sessionID, windowID, label string) (string, error) {
	resolved, err := attachForWindow(ctx, client, sessionID, windowID)
	if err != nil {
		return "", err
	}
	defer detachBestEffort(ctx, client, resolved)
	err = client.Call(ctx, "session.set_window_label", map[string]any{
		"session_id": resolved,
		"window_id":  windowID,
		"label":      label,
	}, nil)
	if IsCode(err, "session_not_found") {
		return "", fmt.Errorf("%w: %s", ErrSessionNotFound, resolved)
	}
	if IsCode(err, "not_found") {
		return "", fmt.Errorf("%w: %s", ErrWindowNotFound, windowID)
	}
	return resolved, err
}

// CloseWindow closes a Rex window and every block in it, returning its owning
// session ID. When sessionID is empty, it scans sessions to find windowID.
func CloseWindow(ctx context.Context, client *Client, sessionID, windowID string) (string, error) {
	resolved, err := attachForWindow(ctx, client, sessionID, windowID)
	if err != nil {
		return "", err
	}
	defer detachBestEffort(ctx, client, resolved)
	err = client.Call(ctx, "session.close_window", map[string]any{
		"session_id": resolved,
		"window_id":  windowID,
	}, nil)
	if IsCode(err, "session_not_found") {
		return "", fmt.Errorf("%w: %s", ErrSessionNotFound, resolved)
	}
	if IsCode(err, "not_found") {
		return "", fmt.Errorf("%w: %s", ErrWindowNotFound, windowID)
	}
	return resolved, err
}

// KillSession destroys a Rex session and every block in it. Rex delivers
// session_destroyed before session.destroy returns.
func KillSession(ctx context.Context, client *Client, sessionID string) error {
	if err := attachSession(ctx, client, sessionID); err != nil {
		return err
	}
	err := client.Call(ctx, "session.destroy", map[string]any{
		"session_id": sessionID,
	}, nil)
	if IsCode(err, "session_not_found") {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	return err
}
