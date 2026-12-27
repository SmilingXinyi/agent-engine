package local

import (
	"context"
	"fmt"

	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	engine "github.com/SmilingXinyi/agent-engine/workspace"
	runtimeprot "github.com/SmilingXinyi/agent-engine/workspace/protocol"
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

	settings := workspace.runtimeConfig(model)
	settings.Compression = &config
	runtime, err := engine.New(runtimeprot.Options{Config: settings, Provider: workspace.provider, ModelHooks: workspace.modelHooks})
	if err != nil {
		return report, err
	}
	state, report, err := runtime.Compress(runCtx, runtimeprot.State{Messages: messages})
	if err != nil || report.SummarizedRounds == 0 {
		return report, err
	}
	if err := runCtx.Err(); err != nil {
		return report, err
	}
	return report, workspace.saveCheckpoint(sequence, run.runID, state.Messages)
}
