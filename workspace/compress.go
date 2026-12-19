package workspace

import (
	"context"
	"fmt"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

// Compress summarizes the saved model context immediately. The audit history
// remains unchanged. An empty model uses the workspace default.
func (workspace *Workspace) Compress(ctx context.Context, model string) (report compressionprot.Result, err error) {
	workspace.mu.Lock()
	if err := workspace.ready(); err != nil {
		workspace.mu.Unlock()
		return report, err
	}
	if workspace.checkpointErr != nil {
		workspace.mu.Unlock()
		return report, workspace.checkpointErr
	}
	if err := ctx.Err(); err != nil {
		workspace.mu.Unlock()
		return report, err
	}
	if workspace.config.Compression == nil {
		workspace.mu.Unlock()
		return report, fmt.Errorf("context compression is disabled")
	}
	if model == "" {
		model = workspace.config.Model
	}
	config := workspace.config.Compression.Clone()
	if model != workspace.config.Model {
		preset, exists := workspace.turnModels[model]
		if !exists {
			workspace.mu.Unlock()
			return report, fmt.Errorf("model %q is not available on the configured workspace service", model)
		}
		if workspace.usePresetWindow {
			config.ContextWindow = preset.ContextWindow
		}
	}
	// Checkpoints are anchored to a completed run. Preserve any later
	// incomplete runs as a journal suffix when restoring the checkpoint.
	var sequence uint64
	var run completedRun
	for candidate, completed := range workspace.history.completedRuns {
		if candidate > sequence {
			sequence, run = candidate, completed
		}
	}
	if sequence == 0 {
		workspace.mu.Unlock()
		return report, nil
	}
	messages := workspace.modelHistory()
	suffix := workspace.history.snapshotAfter(run.messageCount)
	messages = messages[:len(messages)-len(suffix)]
	messages = append([]aiprot.Message{aiprot.TextMessage(aiprot.RoleSystem, workspace.system)}, messages...)
	runCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(workspace.lifetime, cancel)
	done := make(chan struct{})
	workspace.runCancel, workspace.runDone = cancel, done
	workspace.mu.Unlock()
	defer func() {
		stop()
		cancel()
		workspace.mu.Lock()
		workspace.runCancel, workspace.runDone = nil, nil
		close(done)
		workspace.mu.Unlock()
	}()

	// An explicit request summarizes all completed rounds.
	keep := 0
	config.KeepRecentRounds, config.MaxRecentRounds = &keep, 0
	compressor, err := compression.New(config, workspace.client.Generate)
	if err != nil {
		return report, err
	}
	report, err = compressor.Compact(runCtx, compressionprot.Request{
		Model: model, Messages: messages, ForceSummary: true,
		ProviderOptions: workspace.config.ProviderOptions,
	})
	if err != nil || report.SummarizedRounds == 0 {
		return report, err
	}
	if err := runCtx.Err(); err != nil {
		return report, err
	}
	return report, workspace.saveCheckpoint(sequence, run.runID, report.Messages)
}
