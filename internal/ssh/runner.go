package ssh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.kenn.io/kit/openssh"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/service"
)

type sshProcessRunner func(
	context.Context,
	[]string,
	string,
	[]string,
) (int, error)

type runnerOptions struct {
	Run        sshProcessRunner
	Version    InteractiveVersionPolicy
	Executable string
}

func NewRunner(
	privateDirectory string,
	request LeaseRequest,
	target ResolvedTarget,
) (openssh.RunSSH, error) {
	return newRunner(privateDirectory, request, target, runnerOptions{})
}

func newRunner(
	privateDirectory string,
	request LeaseRequest,
	target ResolvedTarget,
	options runnerOptions,
) (openssh.RunSSH, error) {
	projection := executionProjection(target)
	environment := credentials.StripEnvironment(request.Environment, []string{
		"SSH_ASKPASS",
		"SSH_ASKPASS_REQUIRE",
		"DISPLAY",
		askpassHandleEnvironment,
	})
	version := options.Version
	if version == nil {
		version = NewVersionPolicy(func(ctx context.Context) (string, error) {
			return runSSHVersion(ctx, request.WorkingDirectory, environment)
		})
	}
	return func(ctx context.Context, managerArguments []string) (int, error) {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		browser := newBrowserAuthenticationWriter(ctx, request, target, cancel)
		defer browser.close()
		run := options.Run
		if run == nil {
			run = func(ctx context.Context, arguments []string, directory string, environment []string) (int, error) {
				return runSSHProcess(ctx, arguments, directory, environment,
					func(ctx context.Context, argv []string, directory string, environment []string, input []byte) ([]byte, []byte, int, error) {
						return runOutputWithStderr(ctx, argv, directory, environment, input, false, browser)
					})
			}
		}
		arguments, cleanup, err := materializeProjection(privateDirectory, projection)
		if err != nil {
			return -1, err
		}
		askpass, err := NewAskpass(ctx, privateDirectory, AskpassOptions{
			Version:     version,
			Executable:  options.Executable,
			Environment: environment,
			Prompt:      request.Prompt,
			Describe: func(message, _ string) (service.OperationPrompt, error) {
				prompt := service.OperationPrompt{Kind: "ssh_authentication", Sensitive: true}
				hopCount := request.promptTargetCount
				if hopCount == 0 {
					hopCount = 1
				}
				details := map[string]any{
					"logical_target":   promptTargetDetails(target.LogicalTarget),
					"effective_target": promptTargetDetails(target.EffectiveTarget),
					"display_target":   target.DisplayTarget,
					"hop_index":        request.promptTargetIndex,
					"hop_count":        hopCount,
				}
				// OpenSSH's host-key confirmation uses RP_ECHO, not the
				// permission prompt that sets SSH_ASKPASS_PROMPT=confirm.
				// Require the complete structured question regardless of hint.
				if hostKey, err := parseHostKeyPrompt(message); err == nil {
					prompt.Kind = "ssh_host_key"
					prompt.Sensitive = false
					details["host_key"] = map[string]any{
						"host":        hostKey.Host,
						"algorithm":   hostKey.Algorithm,
						"fingerprint": hostKey.Fingerprint,
					}
				}
				prompt.Details = details
				return prompt, nil
			},
		})
		if err != nil {
			return -1, errors.Join(err, cleanup())
		}
		arguments = append(arguments, managerArguments...)
		exitCode, runErr := run(
			ctx,
			arguments,
			request.WorkingDirectory,
			askpass.Environment(),
		)
		closeErr := askpass.Close()
		// Prompt failures carry a more specific category than the SSH exit.
		return exitCode, errors.Join(askpass.Err(), context.Cause(ctx), runErr, closeErr, cleanup())
	}, nil
}

func sshProcessError(stderr []byte, exitCode int, cause error) error {
	if exitCode == 0 && cause == nil {
		return nil
	}
	// Keep the final diagnostic within the operation message budget. SSH may
	// print a banner before the reason it could not connect.
	const diagnosticLimit = 8 << 10
	truncated := len(stderr) > diagnosticLimit
	if truncated {
		stderr = stderr[len(stderr)-diagnosticLimit:]
	}
	diagnostic := strings.TrimSpace(strings.ToValidUTF8(string(stderr), "?"))
	message := fmt.Sprintf("SSH command failed (exit status %d).", exitCode)
	if diagnostic != "" {
		if truncated {
			diagnostic = "[earlier output omitted]\n" + diagnostic
		}
		message += "\n" + diagnostic
	}
	return service.NewError(service.SSHConnectionFailed, message, true,
		map[string]any{"exit_code": exitCode}, cause)
}

func promptTargetDetails(target Target) map[string]any {
	details := map[string]any{"hostname": target.Hostname}
	if target.User != "" {
		details["user"] = target.User
	}
	if target.Port != 0 {
		details["port"] = target.Port
	}
	return details
}

func runSSHVersion(
	ctx context.Context,
	workingDirectory string,
	environment []string,
) (string, error) {
	stdout, stderr, _, err := runOutput(
		ctx,
		[]string{"ssh", "-V"},
		workingDirectory,
		environment,
		nil,
	)
	return string(stderr) + string(stdout), err
}

func executionProjection(target ResolvedTarget) ExecutionProjection {
	projection := target.Projection
	if target.StrictHostKeyChecking != "" {
		projection.Arguments = append(
			append([]string(nil), projection.Arguments...),
			"-o", "StrictHostKeyChecking="+target.StrictHostKeyChecking,
		)
	}
	return projection
}

func materializeProjection(
	privateDirectory string,
	projection ExecutionProjection,
) ([]string, func() error, error) {
	arguments := append([]string(nil), projection.Arguments...)
	if len(projection.PrivateConfig) == 0 {
		return arguments, func() error { return nil }, nil
	}
	if err := safefileio.EnsurePrivateDir(privateDirectory); err != nil {
		return nil, nil, err
	}
	file, err := os.CreateTemp(privateDirectory, "config-")
	if err != nil {
		return nil, nil, err
	}
	path := file.Name()
	cleanup := func() error {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, line := range projection.PrivateConfig {
		if _, err := file.WriteString(line + "\n"); err != nil {
			_ = file.Close()
			_ = cleanup()
			return nil, nil, err
		}
	}
	if err := file.Close(); err != nil {
		_ = cleanup()
		return nil, nil, err
	}
	return replaceConfigPath(arguments, path), cleanup, nil
}

func replaceConfigPath(arguments []string, path string) []string {
	for index := 0; index+1 < len(arguments); index++ {
		if arguments[index] == "-F" {
			arguments[index+1] = path
			return arguments
		}
	}
	return append([]string{"-F", path}, arguments...)
}
