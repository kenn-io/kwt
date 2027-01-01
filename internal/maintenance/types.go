// Package maintenance inspects and repairs local worktree consistency without
// consulting pull-request providers.
package maintenance

import (
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/registry"
	shared "go.kenn.io/kwt/worktree"
)

const SchemaVersion = 1

type FindingCode string

const (
	BrokenWorktreeBacklink       FindingCode = "broken_worktree_backlink"
	AmbiguousWorktreeBacklink    FindingCode = "ambiguous_worktree_backlink"
	MissingWorktreeDirectory     FindingCode = "missing_worktree_directory"
	ReplacedWorktreeRegistration FindingCode = "replaced_worktree_registration"
	StaleRegistryEntry           FindingCode = "stale_registry_entry"
	UnverifiedRegistryEntry      FindingCode = "unverified_registry_entry"
	MissingGeneration            FindingCode = "missing_generation"
	RegistryGenerationMismatch   FindingCode = "registry_generation_mismatch"
	DuplicateRegistryEntry       FindingCode = "duplicate_registry_entry"
	ProjectUnreachable           FindingCode = "project_unreachable"
	RepositoryIdentityMismatch   FindingCode = "repository_identity_mismatch"
	ProjectPathMoved             FindingCode = "project_path_moved"
	StaleProjectRegistration     FindingCode = "stale_project_registration"
	AmbiguousProjectRelocation   FindingCode = "ambiguous_project_relocation"
	GoTrimpathDisabled           FindingCode = "go_trimpath_disabled"
)

type ProjectRepairAction string

const (
	RelocateProject ProjectRepairAction = "relocate"
	RemoveProject   ProjectRepairAction = "remove"
)

// ProjectRepairCondition carries the raw compare-and-swap token and the live
// target facts that the fixer must revalidate. It is deliberately excluded
// from reports because the persisted project may contain sensitive values.
type ProjectRepairCondition struct {
	Action           ProjectRepairAction
	Expected         config.ProjectRegistration
	TargetRoot       string
	TargetCommonDir  string
	TargetRepository string
}

// RegistryAliasRepairCondition carries the complete observed alias group for
// one atomic registry compare-and-swap. A nil Retained entry removes a
// confirmed-absent group. It is excluded from serialized reports.
type RegistryAliasRepairCondition struct {
	Expected []*registry.WorktreeEntry
	Retained *registry.WorktreeEntry
}

type Severity string

const (
	SeverityWarning Severity = "warning"
	SeverityError   Severity = "error"
)

type Finding struct {
	// Commands lists the parts of Remediation that the user copies, in order. A
	// command whose only arguments are flags does not need to be listed.
	Commands            []string                      `json:"-"`
	Code                FindingCode                   `json:"code"`
	Severity            Severity                      `json:"severity"`
	Path                string                        `json:"path,omitempty"`
	Message             string                        `json:"message"`
	Remediation         string                        `json:"remediation"`
	Fixable             bool                          `json:"fixable"`
	Evidence            map[string]string             `json:"evidence,omitempty"`
	ProjectRepair       *ProjectRepairCondition       `json:"-"`
	RegistryAliasRepair *RegistryAliasRepairCondition `json:"-"`
}

type RepositoryReport struct {
	Root               string         `json:"root,omitempty"`
	CommonDir          string         `json:"common_dir,omitempty"`
	RepositoryIdentity string         `json:"repository_identity,omitempty"`
	ProjectNames       []string       `json:"project_names,omitempty"`
	CreatingWorktree   string         `json:"creating_worktree,omitempty"`
	Worktrees          []shared.Entry `json:"worktrees,omitempty"`
	Findings           []Finding      `json:"findings"`
	Advisories         []Finding      `json:"advisories,omitempty"`
}

type Summary struct {
	Healthy         bool `json:"healthy"`
	Repositories    int  `json:"repositories"`
	Findings        int  `json:"findings"`
	FixableFindings int  `json:"fixable_findings"`
	ManualFindings  int  `json:"manual_findings"`
	FixedFindings   int  `json:"fixed_findings,omitempty"`
	Advisories      int  `json:"advisories,omitempty"`
}

type Report struct {
	SchemaVersion int                `json:"schema_version"`
	Command       string             `json:"command"`
	Fix           bool               `json:"fix"`
	Fixed         []RepositoryReport `json:"fixed,omitempty"`
	Repositories  []RepositoryReport `json:"repositories"`
	Summary       Summary            `json:"summary"`
}

// RepositorySnapshot is the provider-free local state for one Git common
// directory before findings are classified.
type RepositorySnapshot struct {
	Root                     string
	CommonDir                string
	RepositoryIdentity       string
	LiveRepositoryIdentities map[string]string
	Worktrees                []shared.Entry
	// Incomplete means that a worktree has a .git that names nothing.
	Incomplete       bool
	CreatingWorktree string
}
