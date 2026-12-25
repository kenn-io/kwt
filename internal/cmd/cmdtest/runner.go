package cmdtest

import (
	"context"

	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

type RecordingRunner struct {
	ExpectedSession  string
	Ensured          bool
	Attached         bool
	SessionName      string
	WorkingDirectory string
	Generation       string
	Layout           models.Layout
	Endpoint         workspaceRuntime.Endpoint
	AttachedEndpoint workspaceRuntime.Endpoint
}

func (r *RecordingRunner) Establish(
	_ context.Context, sessionName, workingDirectory string, layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	r.Ensured = true
	r.SessionName = sessionName
	r.WorkingDirectory = workingDirectory
	r.Layout = layout
	endpoint := r.Endpoint
	if endpoint.SessionName == "" {
		endpoint = CanonicalEndpoint(sessionName)
	}
	r.Endpoint = endpoint
	return endpoint, nil
}

func (r *RecordingRunner) EstablishWithGeneration(
	ctx context.Context,
	sessionName, workingDirectory, generation string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	endpoint, err := r.Establish(ctx, sessionName, workingDirectory, layout)
	r.Generation = generation
	return endpoint, err
}

// EstablishExpectedWithGeneration mirrors the manager contract: an endpoint
// other than the expected session is rejected before anything is ensured.
func (r *RecordingRunner) EstablishExpectedWithGeneration(
	ctx context.Context,
	sessionName, expectedSession, workingDirectory, generation string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	r.ExpectedSession = expectedSession
	resolved := r.Endpoint.SessionName
	if resolved == "" {
		resolved = sessionName
	}
	if resolved != expectedSession {
		return workspaceRuntime.Endpoint{}, workspaceRuntime.ErrSessionChanged
	}
	return r.EstablishWithGeneration(ctx, sessionName, workingDirectory, generation, layout)
}

// EstablishDirectory follows Sessions: without an expected session it
// establishes directly; otherwise the expected session must match first.
func (r *RecordingRunner) EstablishDirectory(
	ctx context.Context,
	sessionName, expectedSession, workingDirectory, _ string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	if expectedSession == "" {
		return r.Establish(ctx, sessionName, workingDirectory, layout)
	}
	return r.EstablishExpectedWithGeneration(ctx, sessionName, expectedSession, workingDirectory, "", layout)
}

func (r *RecordingRunner) Attach(
	_ context.Context,
	endpoint workspaceRuntime.Endpoint,
) error {
	r.Attached = true
	r.AttachedEndpoint = endpoint
	return nil
}
