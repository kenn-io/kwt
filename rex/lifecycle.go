package rex

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const detachCleanupTimeout = 2 * time.Second

// ErrKillOutcomeUncertain reports that session.destroy was sent to the Rex
// server, but the control connection failed or timed out before a protocol
// reply arrived. Callers must reconcile against a fresh running inventory.
var ErrKillOutcomeUncertain = errors.New("the Rex session destroy outcome is uncertain")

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
	if err := checkWindowID(windowID); err != nil {
		return "", err
	}
	if sessionID != "" {
		if err := checkSessionID(sessionID); err != nil {
			return "", err
		}
		if err := attachSession(ctx, client, sessionID); err != nil {
			return "", err
		}
		return sessionID, nil
	}
	found, _, err := client.sessionWithWindow(ctx, windowID)
	return found, err
}

// RenameSession sets a Rex session's label and returns the effective label
// stored by Rex (which trims surrounding whitespace and restores a server
// default when label is empty).
//
// RenameSession, RenameWindow, and CloseWindow attach client to the session
// for the call and detach it afterwards. Give them a client that is not
// following that session, or it stops receiving the session's events.
func RenameSession(ctx context.Context, client *Client, sessionID, label string) (string, error) {
	if err := checkSessionID(sessionID); err != nil {
		return "", err
	}
	if err := attachSession(ctx, client, sessionID); err != nil {
		return "", err
	}
	defer detachBestEffort(ctx, client, sessionID)
	err := client.Call(ctx, "session.set_label", map[string]any{
		"session_id": sessionID,
		"label":      label,
	}, nil)
	if IsCode(err, "session_not_found") {
		return "", fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if err != nil {
		return "", err
	}
	var view sessionView
	if err := client.Call(ctx, "session.view", map[string]string{"session_id": sessionID}, &view); err != nil {
		if IsCode(err, "session_not_found") {
			return "", fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
		return "", err
	}
	return view.Label, nil
}

// RenameWindow sets a Rex window's label and returns its owning session ID
// and the effective label stored by Rex. When sessionID is empty, it scans
// sessions to find windowID.
func RenameWindow(
	ctx context.Context, client *Client, sessionID, windowID, label string,
) (owningSessionID, storedLabel string, err error) {
	resolved, err := attachForWindow(ctx, client, sessionID, windowID)
	if err != nil {
		return "", "", err
	}
	defer detachBestEffort(ctx, client, resolved)
	err = client.Call(ctx, "session.set_window_label", map[string]any{
		"session_id": resolved,
		"window_id":  windowID,
		"label":      label,
	}, nil)
	if IsCode(err, "session_not_found") {
		return "", "", fmt.Errorf("%w: %s", ErrSessionNotFound, resolved)
	}
	if IsCode(err, "not_found") {
		return "", "", fmt.Errorf("%w: %s", ErrWindowNotFound, windowID)
	}
	if err != nil {
		return "", "", err
	}
	var view sessionView
	if err := client.Call(ctx, "session.view", map[string]string{"session_id": resolved}, &view); err != nil {
		if IsCode(err, "session_not_found") {
			return "", "", fmt.Errorf("%w: %s", ErrSessionNotFound, resolved)
		}
		return "", "", err
	}
	for _, w := range view.Windows {
		if w.WindowID == windowID {
			return resolved, w.Label, nil
		}
	}
	return "", "", fmt.Errorf("%w: %s", ErrWindowNotFound, windowID)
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
// session_destroyed before session.destroy returns. If the transport fails or
// ctx ends after session.destroy was dispatched without a Rex protocol error,
// KillSession wraps ErrKillOutcomeUncertain so callers reconcile rather than
// treating the failure as definitive. It leaves client attached to the
// session when Rex refuses the destroy.
func KillSession(ctx context.Context, client *Client, sessionID string) error {
	if err := checkSessionID(sessionID); err != nil {
		return err
	}
	if err := attachSession(ctx, client, sessionID); err != nil {
		return err
	}
	err := client.Call(ctx, "session.destroy", map[string]any{
		"session_id": sessionID,
	}, nil)
	if err == nil {
		return nil
	}
	if IsCode(err, "session_not_found") {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	var rexErr *Error
	if errors.As(err, &rexErr) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrKillOutcomeUncertain, err)
}
