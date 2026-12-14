package workspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	mcpprot "github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

const testMCPImage = "\x89PNG\r\n\x1a\nfixture"

type imageTestProvider struct {
	fakeProvider
	capabilities aiprot.Capabilities
}

func (provider imageTestProvider) Capabilities() aiprot.Capabilities { return provider.capabilities }

func TestWorkspaceStoresMCPImagesAndSendsOnlyFreshResults(t *testing.T) {
	for _, mode := range []struct {
		name         string
		imageRole    aiprot.Role
		capabilities aiprot.Capabilities
	}{
		{"native", aiprot.RoleTool, aiprot.Capabilities{ToolResultContent: []aiprot.ContentType{aiprot.ContentImage}}},
		{"attachment", aiprot.RoleUser, aiprot.Capabilities{InputContent: []aiprot.ContentType{aiprot.ContentImage}}},
		{"text-only", "", aiprot.Capabilities{InputContent: []aiprot.ContentType{aiprot.ContentText}}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			root := newProject(t)
			writeJSON(t, filepath.Join(root, ".agents", mcpConfigName), mcpprot.Config{Servers: map[string]mcpprot.ServerConfig{
				"demo": mcpServer(t, filepath.Join(root, "marker"), "render"),
			}})
			encoded := base64.StdEncoding.EncodeToString([]byte(testMCPImage))
			assertImages := func(request aiprot.ModelRequest, role aiprot.Role) {
				t.Helper()
				var roles []aiprot.Role
				for _, message := range request.Messages {
					for _, part := range message.Parts {
						if part.Type == aiprot.ContentImage && part.Media != nil && part.Media.Data == encoded {
							roles = append(roles, message.Role)
						}
						if part.ToolResult != nil {
							for _, content := range part.ToolResult.Content {
								if content.Type == aiprot.ContentImage && content.Media != nil && content.Media.Data == encoded {
									roles = append(roles, message.Role)
								}
							}
						}
					}
				}
				if role == "" && len(roles) != 0 || role != "" && (len(roles) != 1 || roles[0] != role) {
					t.Fatalf("image roles = %v, expected %q", roles, role)
				}
			}
			var callsSeen int
			provider := imageTestProvider{capabilities: mode.capabilities, fakeProvider: func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				callsSeen++
				switch callsSeen {
				case 1:
					assertImages(request, "")
					return calls(aiprot.ToolCall{ID: "image", Name: "demo_render", Arguments: json.RawMessage(`{}`)}), nil
				case 2:
					assertImages(request, mode.imageRole)
					return calls(aiprot.ToolCall{ID: "text", Name: "demo_render", Arguments: json.RawMessage(`{"text_only":true}`)}), nil
				default:
					assertImages(request, "")
					return answer("done"), nil
				}
			}}
			options := protocol.OpenOptions{Provider: provider, Approval: protocol.ApprovalAll}
			workspace := openTest(t, root, options)
			if _, err := workspace.Execute(t.Context(), "Render an image, then check its status"); err != nil {
				t.Fatal(err)
			}
			if callsSeen != 3 {
				t.Fatalf("model calls = %d, expected 3", callsSeen)
			}
			state := filepath.Join(root, ".agents/state")
			journal, err := os.ReadFile(filepath.Join(state, "history.ndjson"))
			if err != nil || bytes.Contains(journal, []byte(encoded)) || !bytes.Contains(journal, []byte(mcpprot.ImageReferencesKey)) {
				t.Fatalf("expected reference-only image history, error = %v", err)
			}
			if err := workspace.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openTest(t, root, options)
			var references []mcpprot.ImageReference
			for _, message := range reopened.History() {
				for _, result := range message.ToolResults() {
					references = append(references, mcpprot.ImageReferences(result.Metadata)...)
				}
			}
			if len(references) != 1 {
				t.Fatalf("recovered references = %#v", references)
			}
			image, err := reopened.runtime.ReadImage(references[0])
			if err != nil || string(image) != testMCPImage {
				t.Fatalf("recovered image = %q, error = %v", image, err)
			}
			if _, err := reopened.Execute(t.Context(), "Continue"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
