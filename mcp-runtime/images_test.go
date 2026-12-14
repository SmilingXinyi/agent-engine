package mcpruntime

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestImageDirectoryStoresReferencesAndSurvivesRestart(t *testing.T) {
	data := []byte("image payload")
	encoded := base64.StdEncoding.EncodeToString(data)
	response := &sdk.CallToolResult{Content: []sdk.Content{
		&sdk.TextContent{Text: "caption"},
		&sdk.ImageContent{Data: data, MIMEType: "image/png"},
	}}
	legacy, err := toolResult(response, nil)
	if err != nil || !strings.Contains(legacy.Text(), encoded) {
		t.Fatalf("unconfigured runtime result = %v, error = %v", legacy, err)
	}
	config := protocol.Config{ImageDirectory: filepath.Join(t.TempDir(), "images")}
	runtime, err := Start(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	result, err := toolResult(response, runtime.images)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := json.Marshal(result)
	if err != nil || bytes.Contains(journal, []byte(encoded)) || !strings.Contains(result.Text(), "caption") {
		t.Fatalf("tool result = %s, error = %v", journal, err)
	}
	references := protocol.ImageReferences(result.Metadata)
	if len(references) != 1 || references[0].MIMEType != "image/png" {
		t.Fatalf("references = %#v", references)
	}
	if _, err := toolResult(response, runtime.images); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(config.ImageDirectory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one image file after repeated capture, got %v (%v)", entries, err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Start(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	actual, err := reopened.ReadImage(references[0])
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("reopened image = %q, error = %v", actual, err)
	}
	if _, err := reopened.ReadImage(protocol.ImageReference{ID: "../outside"}); err == nil {
		t.Fatal("an arbitrary path was accepted as an image reference")
	}
}

func TestImageDirectoryRejectsSymlink(t *testing.T) {
	directory := t.TempDir()
	link := filepath.Join(directory, "images")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(t.Context(), protocol.Config{ImageDirectory: link}); err == nil {
		t.Fatal("configured image directory symlink was accepted")
	}
}
