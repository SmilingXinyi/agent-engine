package workspace

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	mcpruntime "github.com/SmilingXinyi/agent-engine/mcp-runtime"
	mcpprot "github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
)

// mcpImageProvider attaches the preceding step's MCP images only to the
// outbound request. The tool history and context checkpoints retain references.
type mcpImageProvider struct {
	aiprot.Provider
	runtime *mcpruntime.Runtime
}

func (provider mcpImageProvider) Generate(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
	step, _ := strconv.Atoi(request.Metadata[loopprot.MetadataStep])
	capable, ok := provider.Provider.(aiprot.CapabilityProvider)
	if step < 2 || !ok {
		return provider.Provider.Generate(ctx, request)
	}
	capabilities := capable.Capabilities()
	native := slices.Contains(capabilities.ToolResultContent, aiprot.ContentImage)
	if !native && !slices.Contains(capabilities.InputContent, aiprot.ContentImage) {
		return provider.Provider.Generate(ctx, request)
	}
	end := len(request.Messages)
	for end > 0 && request.Messages[end-1].Role == aiprot.RoleUser {
		end-- // Steering can append user input after a tool batch.
	}
	start := end
	for start > 0 && request.Messages[start-1].Role == aiprot.RoleTool {
		start--
	}
	if start == end || start == 0 || request.Messages[start-1].Role != aiprot.RoleAssistant {
		return provider.Provider.Generate(ctx, request)
	}

	messages := slices.Clone(request.Messages)
	var attachments []aiprot.ContentPart
	for index := start; index < end; index++ {
		var updated []aiprot.ContentPart
		for partIndex, part := range messages[index].Parts {
			if part.Type != aiprot.ContentToolResult || part.ToolResult == nil {
				continue
			}
			result := part.ToolResult
			var images []aiprot.ContentPart
			for _, reference := range mcpprot.ImageReferences(result.Metadata) {
				if err := ctx.Err(); err != nil {
					return aiprot.ModelResponse{}, err
				}
				data, err := provider.runtime.ReadImage(reference)
				if err != nil {
					return aiprot.ModelResponse{}, fmt.Errorf("read MCP image for tool %q: %w", result.ToolName, err)
				}
				images = append(images, aiprot.ContentPart{Type: aiprot.ContentImage, Media: &aiprot.MediaContent{
					MIMEType: reference.MIMEType, Data: base64.StdEncoding.EncodeToString(data),
				}})
			}
			if len(images) == 0 {
				continue
			}
			if native {
				if updated == nil {
					updated = slices.Clone(messages[index].Parts)
				}
				toolResult := *result
				toolResult.Content = slices.Concat(result.Content, images)
				updated[partIndex].ToolResult = &toolResult
				continue
			}
			attachments = append(attachments, aiprot.ContentPart{Type: aiprot.ContentText,
				Text: fmt.Sprintf("Images from tool call %q.", result.ToolCallID)})
			attachments = append(attachments, images...)
		}
		if updated != nil {
			messages[index].Parts = updated
		}
	}
	if len(attachments) > 0 {
		observation := aiprot.Message{Role: aiprot.RoleUser, Parts: attachments}
		messages = slices.Insert(messages, end, observation)
	}
	request.Messages = messages
	return provider.Provider.Generate(ctx, request)
}
