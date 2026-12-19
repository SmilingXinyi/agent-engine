// Package filesystem provides text file and directory tools confined to a root.
package filesystem

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
)

// Each execution opens and closes its own root; tools hold no file descriptors
// and can be shared across requests without a Close lifecycle.
func prepareOptions(options protocol.FilesystemOptions) (protocol.FilesystemOptions, error) {
	if strings.TrimSpace(options.Root) == "" {
		return options, fmt.Errorf("filesystem root is required")
	}
	if options.MaxReadBytes < 0 || options.MaxWriteBytes < 0 || options.MaxPatchBytes < 0 || options.MaxEntries < 0 ||
		options.MaxReadBytes == math.MaxInt || options.MaxEntries == math.MaxInt {
		return options, fmt.Errorf("filesystem limits must be nonnegative and read/entry limits must be below MaxInt")
	}
	if options.MaxReadBytes == 0 {
		options.MaxReadBytes = protocol.DefaultMaxReadBytes
	}
	if options.MaxWriteBytes == 0 {
		options.MaxWriteBytes = protocol.DefaultMaxWriteBytes
	}
	if options.MaxPatchBytes == 0 {
		options.MaxPatchBytes = protocol.DefaultMaxPatchBytes
	}
	if options.MaxEntries == 0 {
		options.MaxEntries = protocol.DefaultMaxEntries
	}
	options.ProtectedDirectories = slices.Clone(options.ProtectedDirectories)
	for _, directory := range options.ProtectedDirectories {
		if strings.TrimSpace(directory) == "" || !filepath.IsLocal(directory) {
			return options, fmt.Errorf("protected directory must be a non-empty relative path inside the filesystem root")
		}
	}
	rootPath, err := filepath.Abs(options.Root)
	if err != nil {
		return options, err
	}
	// Resolve the configured root once; arguments remain relative to this root.
	options.Root, err = filepath.EvalSymlinks(rootPath)
	if err != nil {
		return options, fmt.Errorf("resolve filesystem root: %w", err)
	}
	root, err := os.OpenRoot(options.Root)
	if err != nil {
		return options, fmt.Errorf("open filesystem root: %w", err)
	}
	return options, root.Close()
}

func openRoot(ctx context.Context, options protocol.FilesystemOptions, path string) (*os.Root, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(path) == "" || !filepath.IsLocal(path) {
		return nil, fmt.Errorf("path must be a non-empty relative path inside the filesystem root")
	}
	// os.Root enforces containment while opening paths, including symlinks;
	// string prefix checks or EvalSymlinks alone cannot enforce this boundary.
	return os.OpenRoot(options.Root)
}

// openWritableParent pins the actual directory used for mutations. Keep the
// original spelling of the parent path so symlinks followed by .. retain their
// filesystem traversal semantics.
func openWritableParent(root *os.Root, options protocol.FilesystemOptions, path string) (*os.Root, string, error) {
	parentPath, filename := filepath.Split(path)
	if parentPath == "" {
		parentPath = "."
	}
	parent, err := root.OpenRoot(parentPath)
	if err != nil {
		return nil, "", err
	}
	if len(options.ProtectedDirectories) != 0 {
		info, err := parent.Stat(".")
		if err == nil {
			err = checkWritablePath(root, options, parentPath, info)
		}
		if err != nil {
			parent.Close()
			return nil, "", err
		}
	}
	return parent, filename, nil
}

// checkWritablePath compares filesystem identities, including resolved
// ancestors, to catch directory aliases and case-insensitive path spellings.
// The actual mutation must still use os.Root and a verified file or directory
// handle. Like the root boundary, this assumes unrelated writers do not move
// the directories or use hard links or mount aliases to bypass the policy.
func checkWritablePath(root *os.Root, options protocol.FilesystemOptions, path string, expected os.FileInfo) error {
	// filepath.Join would collapse .. before following preceding symlinks.
	resolved, err := filepath.EvalSymlinks(options.Root + string(os.PathSeparator) + path)
	if err != nil {
		return fmt.Errorf("resolve file modification target: %w", err)
	}
	resolved, err = filepath.Rel(options.Root, resolved)
	if err != nil || !filepath.IsLocal(resolved) {
		return fmt.Errorf("resolved file modification target is outside the filesystem root")
	}
	actual, err := root.Stat(resolved)
	if err != nil {
		return err
	}
	if !os.SameFile(expected, actual) {
		return fmt.Errorf("file modification target changed while resolving path")
	}
	if !actual.IsDir() {
		resolved = filepath.Dir(resolved)
	}
	for _, directory := range options.ProtectedDirectories {
		protected, err := root.Stat(directory)
		if err != nil {
			return fmt.Errorf("inspect protected directory %q: %w", directory, err)
		}
		if !protected.IsDir() {
			return fmt.Errorf("protected path %q is not a directory", directory)
		}
		for ancestor := resolved; ; ancestor = filepath.Dir(ancestor) {
			info, err := root.Stat(ancestor)
			if err != nil {
				return err
			}
			if os.SameFile(protected, info) {
				return fmt.Errorf("file modification is not allowed in protected directory %q", directory)
			}
			if filepath.Dir(ancestor) == ancestor {
				break
			}
		}
	}
	return nil
}
