// Package protocol defines built-in tool configuration and structured results.
// Executable tools use ai-tool-loop/protocol.Tool directly.
package protocol

import "context"

const (
	ReadFile      = "read_file"
	WriteFile     = "write_file"
	ApplyPatch    = "apply_patch"
	ListDirectory = "list_directory"
	Shell         = "shell"
	AskUser       = "ask_user"
)

const (
	DefaultMaxReadBytes   = 1 << 20
	DefaultMaxWriteBytes  = 1 << 20
	DefaultMaxPatchBytes  = 2 << 20
	DefaultMaxEntries     = 1000
	DefaultTimeoutSeconds = 30
	DefaultMaxOutputBytes = 64 << 10
)

// Config selects compiled-in tools. Only explicitly listed, non-disabled tools
// are built; an empty configuration enables nothing.
type Config struct {
	BuiltinTools map[string]ToolConfig `json:"builtinTools"`
	Filesystem   FilesystemOptions     `json:"filesystem,omitempty"`
	Shell        ShellOptions          `json:"shell,omitempty"`
}

type ToolConfig struct {
	Disabled bool `json:"disabled,omitempty"`
}

// FilesystemOptions restricts file tools to Root. Zero limits use defaults.
// Relative roots are resolved against the process working directory at build time.
type FilesystemOptions struct {
	Root          string `json:"root"`
	MaxReadBytes  int    `json:"maxReadBytes,omitempty"`
	MaxWriteBytes int    `json:"maxWriteBytes,omitempty"`
	MaxPatchBytes int    `json:"maxPatchBytes,omitempty"`
	MaxEntries    int    `json:"maxEntries,omitempty"`
	// ProtectedDirectories are root-relative directories that write_file and
	// apply_patch may not modify. Only the embedding application sets this rule.
	ProtectedDirectories []string `json:"-"`
}

// ShellOptions controls command execution. Dir is an initial working directory,
// not a filesystem restriction. Executable defaults to sh and must accept -c.
type ShellOptions struct {
	Dir            string `json:"dir"`
	Executable     string `json:"executable,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
	MaxOutputBytes int    `json:"maxOutputBytes,omitempty"`
}

type DirectoryEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// PatchResult describes a successful, single-file unified diff update.
type PatchResult struct {
	Path         string `json:"path"`
	HunksApplied int    `json:"hunks_applied"`
	BytesWritten int    `json:"bytes_written"`
}

// CommandResult retains bounded stdout/stderr. A nonzero exit code also sets
// ToolResult.IsError; launch failures and cancellation return Go errors.
type CommandResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated"`
}

// Dependencies are supplied by the application for explicitly enabled tools.
type Dependencies struct {
	AskUser AskUserFunc
}

// AskUserFunc returns the user's reply, which may be a suggested choice or free text.
type AskUserFunc func(context.Context, UserQuestion) (string, error)

type UserQuestion struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices,omitempty"`
}
