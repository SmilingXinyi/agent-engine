package workspace

import (
	"context"
	"errors"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

func TestCompressPersistsModelContext(t *testing.T) {
	root := newCheckpointProject(t)
	var summaries int
	fail := false
	options := protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Metadata[compressionprot.MetadataPurpose] == compressionprot.PurposeSummary {
			summaries++
			if fail {
				return aiprot.ModelResponse{}, errors.New("summary failed")
			}
			return answer(checkpointSummary), nil
		}
		if request.Messages[len(request.Messages)-1].Text() == "continue" {
			found := false
			for _, message := range request.Messages {
				found = found || compressionprot.IsSummary(message)
			}
			if !found {
				t.Error("model did not receive compressed context")
			}
		}
		return answer("done"), nil
	})}
	instance := openTest(t, root, options)
	if report, err := instance.Compress(t.Context(), ""); err != nil || report.SummarizedRounds != 0 {
		t.Fatalf("empty context: %+v, %v", report, err)
	}
	if _, err := instance.Execute(t.Context(), "original"); err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := instance.Compress(t.Context(), ""); err == nil || instance.checkpoint != nil {
		t.Fatalf("failed summary changed checkpoint: %v", err)
	}
	fail = false
	report, err := instance.Compress(t.Context(), "")
	if err != nil || report.SummarizedRounds == 0 || summaries != 2 {
		t.Fatalf("compression: %+v, %v, calls=%d", report, err, summaries)
	}
	if instance.History()[0].Text() != "original" {
		t.Fatal("audit history changed")
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, root, options)
	if _, err := reopened.Execute(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
}
