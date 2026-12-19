package filesystem_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-tools/filesystem"
	"github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
)

func newTools(t *testing.T, options protocol.FilesystemOptions) map[string]loopprot.Tool {
	t.Helper()
	tools := make(map[string]loopprot.Tool)
	for _, constructor := range []func(protocol.FilesystemOptions) (loopprot.Tool, error){filesystem.NewReadTool, filesystem.NewWriteTool, filesystem.NewListTool} {
		tool, err := constructor(options)
		if err != nil {
			t.Fatal(err)
		}
		tools[tool.Definition.Name] = tool
	}
	return tools
}

func TestWriteReadAndListRealFiles(t *testing.T) {
	root := t.TempDir()
	tools := newTools(t, protocol.FilesystemOptions{Root: root})
	ctx := context.Background()
	for _, content := range []string{"你好，世界", "replacement", ""} {
		arguments, _ := json.Marshal(map[string]string{"path": "note.txt", "content": content})
		written, err := tools[protocol.WriteFile].Execute(ctx, arguments)
		if err != nil || written.IsError {
			t.Fatalf("write=%+v err=%v", written, err)
		}
		actual, err := os.ReadFile(filepath.Join(root, "note.txt"))
		if err != nil || string(actual) != content {
			t.Fatalf("disk=%q err=%v", actual, err)
		}
		read, err := tools[protocol.ReadFile].Execute(ctx, json.RawMessage(`{"path":"note.txt"}`))
		if err != nil || read.Text() != content {
			t.Fatalf("read=%+v err=%v", read, err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "a-directory"), 0700); err != nil {
		t.Fatal(err)
	}
	listed, err := tools[protocol.ListDirectory].Execute(ctx, json.RawMessage(`{"path":"."}`))
	if err != nil {
		t.Fatal(err)
	}
	var entries []protocol.DirectoryEntry
	if err := json.Unmarshal([]byte(listed.Text()), &entries); err != nil {
		t.Fatal(err)
	}
	want := []protocol.DirectoryEntry{{Name: "a-directory", Type: "directory"}, {Name: "note.txt", Type: "file"}}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("entries=%+v", entries)
	}
	empty, err := tools[protocol.ListDirectory].Execute(ctx, json.RawMessage(`{"path":"a-directory"}`))
	if err != nil || empty.Text() != "[]" {
		t.Fatalf("empty=%s err=%v", empty.Text(), err)
	}
}

func TestRootBoundaryIncludesSymlinks(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "outside.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	tools := newTools(t, protocol.FilesystemOptions{Root: root})
	for _, path := range []string{"../outside.txt", outside} {
		for name, tool := range tools {
			arguments, _ := json.Marshal(map[string]string{"path": path, "content": "changed"})
			if name != protocol.WriteFile {
				arguments, _ = json.Marshal(map[string]string{"path": path})
			}
			if _, err := tool.Execute(context.Background(), arguments); err == nil {
				t.Fatalf("%s accepted %q", name, path)
			}
		}
	}
	if err := os.Symlink("../outside.txt", filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("..", filepath.Join(root, "parent")); err != nil {
		t.Fatal(err)
	}
	for name, tool := range tools {
		path := "escape"
		if name == protocol.ListDirectory {
			path = "parent"
		}
		arguments := map[string]string{"path": path}
		if name == protocol.WriteFile {
			arguments["content"] = "changed"
		}
		encoded, _ := json.Marshal(arguments)
		if _, err := tool.Execute(context.Background(), encoded); err == nil {
			t.Fatalf("%s followed escaping symlink", name)
		}
	}
	actual, err := os.ReadFile(outside)
	if err != nil || string(actual) != "keep" {
		t.Fatalf("outside=%q err=%v", actual, err)
	}
	if err := os.WriteFile(filepath.Join(root, "inside.txt"), []byte("inside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside.txt", filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}
	read, err := tools[protocol.ReadFile].Execute(context.Background(), json.RawMessage(`{"path":"inside-link"}`))
	if err != nil || read.Text() != "inside" {
		t.Fatalf("internal symlink=%+v err=%v", read, err)
	}
}

func TestProtectedDirectoriesBlockFileMutations(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, ".agents", "state")
	if err := os.MkdirAll(filepath.Join(state, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	protectedFile := filepath.Join(state, "history.ndjson")
	if err := os.WriteFile(protectedFile, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "note"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	options := protocol.FilesystemOptions{Root: root, ProtectedDirectories: []string{".agents/state"}}
	tools := newTools(t, options)
	write := tools[protocol.WriteFile]
	patch := newPatchTool(t, options)
	writeArgs := func(path string) json.RawMessage {
		arguments, _ := json.Marshal(map[string]string{"path": path, "content": "new\n"})
		return arguments
	}
	const diff = "@@ -1 +1 @@\n-old\n+new\n"
	assertProtected := func(t *testing.T, path string) {
		t.Helper()
		if _, err := write.Execute(t.Context(), writeArgs(path)); err == nil || !strings.Contains(err.Error(), "protected directory") {
			t.Fatalf("write to %q was not blocked by protection: %v", path, err)
		}
		if _, err := patch.Execute(t.Context(), patchArguments(path, diff)); err == nil {
			t.Fatalf("patch to %q was not blocked", path)
		}
		actual, err := os.ReadFile(protectedFile)
		if err != nil || string(actual) != "old\n" {
			t.Fatalf("protected file changed: %q, %v", actual, err)
		}
	}
	assertProtected(t, ".agents/state/history.ndjson")
	assertProtected(t, ".agents/state/created.txt")
	if _, err := os.Stat(filepath.Join(state, "created.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new file created inside protected directory: %v", err)
	}
	t.Run("case-insensitive filesystem", func(t *testing.T) {
		path := ".AGENTS/STATE/history.ndjson"
		if _, err := os.Stat(filepath.Join(root, path)); errors.Is(err, os.ErrNotExist) {
			t.Skip("filesystem is case-sensitive")
		} else if err != nil {
			t.Fatal(err)
		}
		assertProtected(t, path)
	})
	t.Run("symbolic links", func(t *testing.T) {
		for _, link := range []struct{ name, target string }{
			{"state-alias", ".agents/state"},
			{"nested-alias", ".agents/state/nested"},
			{"file-alias", ".agents/state/history.ndjson"},
			{"new-alias", ".agents/state/new.txt"},
			{"note-alias", "note"},
			{"real-alias", "real/nested"},
		} {
			if err := os.Symlink(link.target, filepath.Join(root, link.name)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
		assertProtected(t, "state-alias/history.ndjson")
		assertProtected(t, "nested-alias/../history.ndjson")
		assertProtected(t, "file-alias")
		if _, err := write.Execute(t.Context(), writeArgs("new-alias")); err == nil {
			t.Fatal("dangling symlink was followed")
		}
		if _, err := os.Stat(filepath.Join(state, "new.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("new file created through dangling symlink: %v", err)
		}
		if _, err := write.Execute(t.Context(), writeArgs("note-alias")); err != nil {
			t.Fatalf("ordinary final symlink was rejected: %v", err)
		}
		if info, err := os.Lstat(filepath.Join(root, "note-alias")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatal("ordinary symlink was replaced")
		}
		if err := os.MkdirAll(filepath.Join(root, "real", "nested"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "real", "note"), []byte("old\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := patch.Execute(t.Context(), patchArguments("real-alias/../note", diff)); err != nil {
			t.Fatalf("ordinary parent symlink traversal was rejected: %v", err)
		}
		if actual, err := os.ReadFile(filepath.Join(root, "real", "note")); err != nil || string(actual) != "new\n" {
			t.Fatalf("patch used the wrong directory: %q, %v", actual, err)
		}
	})
	if _, err := write.Execute(t.Context(), writeArgs("note")); err != nil {
		t.Fatal(err)
	}
	if actual, err := os.ReadFile(filepath.Join(root, "note")); err != nil || string(actual) != "new\n" {
		t.Fatalf("ordinary write failed: %q, %v", actual, err)
	}
	if result, err := tools[protocol.ReadFile].Execute(t.Context(), json.RawMessage(`{"path":".agents/state/history.ndjson"}`)); err != nil || result.Text() != "old\n" {
		t.Fatalf("protected directory read was rejected: %v", err)
	}
	if _, err := tools[protocol.ListDirectory].Execute(t.Context(), json.RawMessage(`{"path":".agents/state"}`)); err != nil {
		t.Fatalf("protected directory listing was rejected: %v", err)
	}
}

func TestLimitsAndInvalidArgumentsDoNotOverwriteFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "binary"), []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	tools := newTools(t, protocol.FilesystemOptions{Root: root, MaxReadBytes: 3, MaxWriteBytes: 3, MaxEntries: 1})
	for _, test := range []struct{ name, arguments string }{
		{protocol.ReadFile, `{"path":"note"}`},
		{protocol.ReadFile, `{"path":"binary"}`},
		{protocol.ReadFile, `{"path":"."}`},
		{protocol.ReadFile, `{"path":"missing"}`},
		{protocol.ListDirectory, `{"path":"."}`},
		{protocol.ListDirectory, `{"path":"note"}`},
		{protocol.WriteFile, `{"path":"note","content":"oversized"}`},
		{protocol.WriteFile, `{"path":"note"}`},
		{protocol.WriteFile, `{"path":"note","content":null}`},
		{protocol.WriteFile, `{"path":".","content":"x"}`},
		{protocol.WriteFile, `{"path":"missing/child","content":"x"}`},
	} {
		if _, err := tools[test.name].Execute(context.Background(), json.RawMessage(test.arguments)); err == nil {
			t.Fatalf("%s accepted %s", test.name, test.arguments)
		}
	}
	for name, tool := range tools {
		for _, arguments := range []string{`null`, `[]`, `{}`, `{"path":null}`, `{"path":""}`, `{"path":".","unknown":true}`, `{"path":"."} {}`} {
			if _, err := tool.Execute(context.Background(), json.RawMessage(arguments)); err == nil {
				t.Fatalf("%s accepted %s", name, arguments)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		arguments := `{"path":"note"}`
		if name == protocol.WriteFile {
			arguments = `{"path":"note","content":"x"}`
		}
		if _, err := tool.Execute(ctx, json.RawMessage(arguments)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s cancellation=%v", name, err)
		}
	}
	actual, err := os.ReadFile(filepath.Join(root, "note"))
	if err != nil || string(actual) != "keep" {
		t.Fatalf("original=%q err=%v", actual, err)
	}
}

func TestConstructorsValidateDependencies(t *testing.T) {
	for _, options := range []protocol.FilesystemOptions{{}, {Root: filepath.Join(t.TempDir(), "missing")}, {Root: t.TempDir(), MaxReadBytes: -1}} {
		if _, err := filesystem.NewReadTool(options); err == nil {
			t.Fatalf("accepted %+v", options)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte(strings.Repeat("x", 4)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := filesystem.NewReadTool(protocol.FilesystemOptions{Root: file}); err == nil {
		t.Fatal("accepted file as root")
	}
}
