package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// RegisterWorkspace records a directory workspace in the global config.
// The path is expanded and resolved; an empty name defaults to the directory
// base name. Re-registering an existing path updates its name; registering an
// existing name for a different path is an error.
func RegisterWorkspace(workspace models.Workspace) (models.Workspace, error) {
	path, err := normalizeProjectPath(workspace.Path)
	if err != nil {
		return models.Workspace{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return models.Workspace{}, fmt.Errorf("workspace path %s: %w", workspace.Path, err)
	}
	if !info.IsDir() {
		return models.Workspace{}, fmt.Errorf("workspace path %s is not a directory", workspace.Path)
	}
	if err := tmux.ValidateStartDirectory(path); err != nil {
		return models.Workspace{}, err
	}
	// The session name is derived from this text, so record one spelling.
	path = utils.StoredPath(path)
	workspace.Path = path
	if strings.TrimSpace(workspace.Name) == "" {
		workspace.Name = filepath.Base(path)
	}
	workspace.Name = strings.TrimSpace(workspace.Name)
	if workspace.Name == "" {
		return models.Workspace{}, fmt.Errorf("the folder name %q is blank; choose a workspace name with --name", filepath.Base(path))
	}

	var workspaces []models.Workspace
	configPath := filepath.Join(getConfigDir(), configName+"."+configType)
	if _, err := (globalConfigStore{path: configPath}).mutate(
		func(document configDocument) (bool, error) {
			entries, err := document.entries("workspaces")
			if err != nil {
				return false, err
			}
			if err := mapstructure.WeakDecode(entries, &workspaces); err != nil {
				return false, fmt.Errorf("failed to read workspaces: %w", err)
			}
			updated := false
			for i := range workspaces {
				if sameProjectPath(workspaces[i].Path, workspace.Path) {
					workspaces[i] = workspace
					entries[i][spelling(entries[i], "name")] = workspace.Name
					entries[i][spelling(entries[i], "path")] = workspace.Path
					updated = true
					continue
				}
				if strings.EqualFold(workspaces[i].Name, workspace.Name) {
					return false, fmt.Errorf(
						"workspace name %q is already registered for %s; choose another with --name",
						workspace.Name, workspaces[i].Path,
					)
				}
			}
			if !updated {
				workspaces = append(workspaces, workspace)
				entries = append(entries, map[string]any{
					"name": workspace.Name,
					"path": workspace.Path,
				})
			}
			return true, document.Set("workspaces", entries)
		},
	); err != nil {
		return models.Workspace{}, err
	}
	viper.Set("workspaces", workspaces)
	return workspace, nil
}

// UnregisterWorkspace removes a directory workspace from the global config by
// name. The directory itself is never touched.
func UnregisterWorkspace(name string) error {
	return unregisterWorkspace(strings.TrimSpace(name), "")
}

// UnregisterWorkspaceIfPath removes only the confirmed name and absolute path.
func UnregisterWorkspaceIfPath(name, expectedPath string) error {
	if !filepath.IsAbs(expectedPath) || strings.ContainsRune(expectedPath, 0) {
		return fmt.Errorf("expected an absolute workspace path")
	}
	return unregisterWorkspace(name, expectedPath)
}

func unregisterWorkspace(name, expectedPath string) error {
	var workspaces []models.Workspace
	configPath := filepath.Join(getConfigDir(), configName+"."+configType)
	if _, err := (globalConfigStore{path: configPath}).mutate(
		func(document configDocument) (bool, error) {
			entries, err := document.entries("workspaces")
			if err != nil {
				return false, err
			}
			if err := mapstructure.WeakDecode(entries, &workspaces); err != nil {
				return false, fmt.Errorf("failed to read workspaces: %w", err)
			}
			var kept []models.Workspace
			keptEntries := []map[string]any{}
			removed := false
			for i, workspace := range workspaces {
				matches := workspace.Name == name
				if expectedPath == "" {
					matches = strings.EqualFold(workspace.Name, name)
				} else if matches {
					path, err := normalizeProjectPath(workspace.Path)
					if err != nil {
						return false, err
					}
					matches = path == expectedPath
				}
				if matches {
					removed = true
					continue
				}
				kept = append(kept, workspace)
				keptEntries = append(keptEntries, entries[i])
			}
			if !removed {
				if expectedPath != "" {
					return false, fmt.Errorf("workspace registration changed for %q; confirm the current path", name)
				}
				if len(workspaces) == 0 {
					return false, fmt.Errorf("no workspace named %q; no workspaces registered", name)
				}
				names := make([]string, 0, len(workspaces))
				for _, workspace := range workspaces {
					names = append(names, workspace.Name)
				}
				sort.Strings(names)
				return false, fmt.Errorf("no workspace named %q; registered: %s", name, strings.Join(names, ", "))
			}
			workspaces = kept
			return true, document.Set("workspaces", keptEntries)
		},
	); err != nil {
		return err
	}
	viper.Set("workspaces", workspaces)
	return nil
}
