// Package local assembles a local project's tools and owns its append-only
// conversation history. Agent and its existing sequential loop remain stateless.
package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-sdk/providers/openai"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-tools/shell"
	"github.com/SmilingXinyi/agent-engine/cli/guardian"
	"github.com/SmilingXinyi/agent-engine/cli/local/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	mcpruntime "github.com/SmilingXinyi/agent-engine/mcp-runtime"
	engine "github.com/SmilingXinyi/agent-engine/workspace"
	runtimeprot "github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

type Workspace struct {
	mu              sync.Mutex
	root            string
	config          protocol.Config
	turnModels      map[string]modelPreset
	usePresetWindow bool
	options         protocol.OpenOptions
	system          string
	skillListing    string
	tools           []loopprot.Tool
	readOnly        map[string]bool
	subagents       map[string]bool
	provider        aiprot.Provider
	modelHooks      aiprot.Hooks
	guardian        *ai.Client
	policy          *guardian.Policy
	turnPrompts     []string
	history         *history
	compressionLog  journal
	lock            *os.File
	runtime         *mcpruntime.Runtime
	lifetime        context.Context
	stopLifetime    context.CancelFunc
	runCancel       context.CancelFunc
	runDone         chan struct{}
	// Last main model input and the journal position just before its response.
	lastInput      []aiprot.Message
	lastInputCount int
	checkpoint     *contextCheckpoint
	checkpointErr  error
	closed         bool
	closeOnce      sync.Once
	closeErr       error
}

// Open loads a fixed configuration snapshot and explicitly starts its MCP
// resources. It never executes model/tool calls or resumes an interrupted run.
// Close releases resources and the process lock, including on cancelled runs.
func Open(ctx context.Context, directory string, options protocol.OpenOptions) (_ *Workspace, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Approval.Validate(); err != nil {
		return nil, err
	}
	root, err := projectRoot(directory)
	if err != nil {
		return nil, err
	}
	agents := filepath.Join(root, ".agents")
	info, err := os.Lstat(agents)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("workspace is not initialized; run agent-engine init (metadata must be a real directory)")
	}
	lock, err := lockWorkspace(root)
	if err != nil {
		return nil, err
	}
	defer func() {
		if lock != nil {
			err = errors.Join(err, lock.Close())
		}
	}()
	config, err := protocol.LoadConfig(filepath.Join(agents, workspaceConfigName))
	if err != nil {
		return nil, err
	}
	usePresetWindow := config.Compression == nil
	services, err := loadModelServicePresets()
	if err != nil {
		return nil, err
	}
	config, err = resolveModelConfigWithPresets(config, services)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(config.Model) == "" {
		return nil, fmt.Errorf("configure workspace model or AGENT_LLM_MODEL")
	}
	turnModels, err := turnModelPresets(config, services)
	if err != nil {
		return nil, err
	}
	provider, err := workspaceProvider(config, options.Provider)
	if err != nil {
		return nil, err
	}
	projectInstructions, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var skillListing string
	tools, mcpConfig, instructions, err := loadResourcesWithListing(root, string(projectInstructions), options.AskUser, &skillListing, options.BuiltinSkills...)
	if err != nil {
		return nil, err
	}
	if options.RequireShellPurpose {
		for index, tool := range tools {
			if tool.Definition.Name == toolsprot.Shell {
				tools[index] = shell.WithPurpose(tool)
				break
			}
		}
	}
	roles, err := loadSubagentRoles(root, config.Model, string(projectInstructions), tools)
	if err != nil {
		return nil, err
	}
	state := filepath.Join(agents, "state")
	if len(mcpConfig.Servers) > 0 {
		mcpConfig.ImageDirectory = filepath.Join(state, "mcp-media")
	}
	lifetime, stop := context.WithCancel(ctx)
	workspace := &Workspace{
		root: root, config: config, turnModels: turnModels, usePresetWindow: usePresetWindow, options: options,
		tools: tools, lock: lock, lifetime: lifetime, stopLifetime: stop, skillListing: skillListing,
	}
	lock = nil // Workspace now owns the lock.
	if options.Approval == protocol.ApprovalAuto {
		workspace.policy = new(guardian.Policy)
	}
	workspace.readOnly = make(map[string]bool)
	for _, tool := range tools {
		switch tool.Definition.Name {
		case "read_file", "list_directory", "get_skill", "ask_user":
			workspace.readOnly[tool.Definition.Name] = true
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, workspace.Close())
		}
	}()
	workspace.history, err = openHistory(filepath.Join(state, "history.ndjson"), options.Warn)
	if err != nil {
		return nil, err
	}
	if client, ok := provider.(*openai.Provider); ok && !options.DisableTurnTrace {
		provider = client.WithHTTPTrace(workspace.history.trace.httpAttempt)
	}
	if err := workspace.registerSubagents(provider, roles); err != nil {
		return nil, err
	}
	if runID := workspace.history.runID(); runID != "" {
		workspace.warn("Recovered an interrupted run. No calls were replayed; enter a new prompt to continue.")
		if err := workspace.history.completePending(options.Warn); err != nil {
			return nil, err
		}
		if err := workspace.history.append(protocol.RunEnded, runID, protocol.EventData{StopReason: loopprot.StopError, Error: "interrupted before run completion"}); err != nil {
			return nil, err
		}
	}
	if config.Compression != nil {
		if err := workspace.compressionLog.open(filepath.Join(state, "compression.ndjson"), options.Warn, nil); err != nil {
			return nil, err
		}
		workspace.checkpoint, workspace.checkpointErr = workspace.loadContextCheckpoint()
		if workspace.checkpointErr != nil {
			workspace.warn(workspace.checkpointErr.Error())
		}
	}
	workspace.runtime, err = mcpruntime.Start(lifetime, mcpConfig)
	if err != nil {
		return nil, err
	}
	workspace.tools = append(workspace.tools, workspace.runtime.Tools...)
	seen := make(map[string]bool)
	for _, tool := range workspace.tools {
		if seen[tool.Definition.Name] {
			return nil, fmt.Errorf("duplicate workspace tool %q", tool.Definition.Name)
		}
		seen[tool.Definition.Name] = true
	}
	if err := workspace.policy.Prepare(workspace.tools); err != nil {
		return nil, err
	}
	workspace.system = fmt.Sprintf("You are a local workspace assistant. Workspace root: %s\nFile tool paths are relative to this root. Shell and MCP are not sandboxed. Verify tool outcomes before reporting success.", root)
	if instructions != "" {
		workspace.system += "\n\n" + instructions
	}
	if len(workspace.subagents) > 0 {
		workspace.system += "\n\n" + delegationInstructions
	}
	guardRequest := func(ctx context.Context, info aiprot.RequestInfo) error {
		if err := errors.Join(ctx.Err(), workspace.history.healthy(), workspace.compressionLog.poison); err != nil {
			return err
		}
		if info.Request.Metadata[loopprot.MetadataRunID] != "" && slices.ContainsFunc(info.Request.Messages, compressionprot.IsCompactedMessage) {
			workspace.lastInput = info.Request.Messages
			workspace.lastInputCount = len(workspace.history.messages)
		}
		return workspace.history.trace.request(ctx, info)
	}
	recordResponse := func(ctx context.Context, info aiprot.ResponseInfo) error {
		workspace.history.trace.response(ctx, info)
		purpose := info.Request.Metadata[compressionprot.MetadataPurpose]
		if info.Request.Metadata[protocol.GuardianMetadataKey] != "" {
			purpose = "guardian"
		}
		message := info.Response.Message
		if info.Error != nil {
			// A cancelled response may contain a usable text prefix but also
			// incomplete tool arguments. Never replay those calls.
			message = aiprot.Message{}
			if purpose == "" && cancelled(info.Error) && info.Response.Message.Text() != "" {
				message = aiprot.TextMessage(aiprot.RoleAssistant, info.Response.Message.Text())
			}
		}
		hasMessage := purpose == "" && len(message.Parts) > 0
		hasUsage := info.Response.Usage != (aiprot.Usage{})
		if purpose == "" && !hasMessage && !hasUsage && info.Error == nil && info.Response.FinishReason == "" {
			return nil
		}
		modelUsage := protocol.ModelUsageData{
			Model: info.Request.Model, RequestID: info.RequestID, Purpose: purpose,
			ContextTokensEstimate:        compression.MeasureRequest(info.Request),
			ToolDefinitionTokensEstimate: compression.MeasureRequest(aiprot.ModelRequest{Tools: info.Request.Tools}),
			FinishReason:                 info.Response.FinishReason,
		}
		if hasUsage {
			modelUsage.Usage = &info.Response.Usage
		}
		if purpose != "" || (info.Error != nil && len(info.Response.Message.Parts) > 0) {
			text := info.Response.Message.Text()
			modelUsage.ResponseText = &text
		}
		if info.Error != nil {
			modelUsage.Error = historyError(info.Error)
		}
		data := protocol.EventData{ModelUsage: &modelUsage}
		runID := workspace.history.runID()
		if purpose == compressionprot.PurposeSummary || purpose == compressionprot.PurposeToolResultSummary {
			modelUsage.MaxOutputTokens = info.Request.MaxOutputTokens
			modelUsage.DurationMS = info.Duration.Milliseconds()
			data.ToolCallID = info.Request.Metadata[compressionprot.MetadataToolCallID]
			log := &workspace.compressionLog
			return log.write(log.newEvent(protocol.ModelUsage, runID, data))
		}
		if !hasMessage {
			return workspace.history.append(protocol.ModelUsage, runID, data)
		}
		if message.Role == "" {
			message.Role = aiprot.RoleAssistant
		}
		data.Message = &message
		return workspace.history.append(protocol.ModelMessage, runID, data)
	}
	workspace.provider = mcpImageProvider{Provider: provider, runtime: workspace.runtime}
	workspace.modelHooks = aiprot.Hooks{
		OnRequest: []aiprot.RequestHook{guardRequest},
		OnResponse: []aiprot.ResponseHook{recordResponse, func(ctx context.Context, info aiprot.ResponseInfo) error {
			if options.OnModelResponse == nil {
				return nil
			}
			return options.OnModelResponse(ctx, protocol.ModelResponseInfo{ResponseInfo: info, APIType: config.APIType})
		}},
	}
	workspace.guardian = ai.NewClient(workspace.provider, workspace.modelHooks)
	return workspace, nil
}

// LoopMode returns the initial mode from the workspace configuration snapshot.
func (workspace *Workspace) LoopMode() protocol.LoopMode { return workspace.config.LoopMode }

// Model returns the configured model, which is the default for each turn.
func (workspace *Workspace) Model() string { return workspace.config.Model }

// AvailableModels lists the default and the compatible presets on its service.
func (workspace *Workspace) AvailableModels() []string {
	models := make([]string, 0, len(workspace.turnModels)+1)
	models = append(models, workspace.config.Model)
	for model := range workspace.turnModels {
		if model != workspace.config.Model {
			models = append(models, model)
		}
	}
	slices.Sort(models)
	return models
}

// Execute runs one user turn using the configured loop mode.
func (workspace *Workspace) Execute(ctx context.Context, prompt string) (loopprot.Result, error) {
	return workspace.ExecuteTurn(ctx, prompt, protocol.TurnOptions{})
}

// ExecuteTurn runs one user turn with explicit options. Concurrent executions
// and Reset calls fail. Close cancels a running turn and waits for cleanup.
func (workspace *Workspace) ExecuteTurn(ctx context.Context, prompt string, options protocol.TurnOptions) (result loopprot.Result, err error) {
	if options.Steering != nil {
		defer options.Steering.Abandon()
	}
	if err := options.Mode.Validate(); err != nil {
		return result, err
	}
	if options.Mode == "" {
		options.Mode = workspace.LoopMode()
	}
	if options.Mode == protocol.LoopSingle && options.Steering != nil {
		return result, fmt.Errorf("steering requires dual loop mode")
	}
	if options.Mode == protocol.LoopDual && options.Steering == nil {
		options.Steering = new(loopprot.Steering)
	}
	model, compressionConfig := workspace.config.Model, workspace.config.Compression
	if options.Model != "" && options.Model != model {
		preset, exists := workspace.turnModels[options.Model]
		if !exists {
			return result, fmt.Errorf("model %q is not available on the configured workspace service", options.Model)
		}
		model = options.Model
		if compressionConfig != nil && workspace.usePresetWindow {
			override := compressionConfig.Clone()
			override.ContextWindow = preset.ContextWindow
			compressionConfig = &override
		}
	}
	workspace.mu.Lock()
	if err := workspace.ready(); err != nil {
		workspace.mu.Unlock()
		return result, err
	}
	if workspace.checkpointErr != nil {
		workspace.mu.Unlock()
		return result, workspace.checkpointErr
	}
	if strings.TrimSpace(prompt) == "" {
		workspace.mu.Unlock()
		return result, fmt.Errorf("user prompt is required")
	}
	var runCtx context.Context
	var cancel context.CancelFunc
	if workspace.config.TurnTimeoutSeconds > 0 {
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(workspace.config.TurnTimeoutSeconds)*time.Second)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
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
	workspace.turnPrompts = []string{prompt}
	defer func() {
		workspace.history.trace.finish(workspace.warn)
		workspace.turnPrompts = nil
		workspace.lastInput = nil
	}()
	var currentCallID string
	delegations := 0
	tools := make([]loopprot.Tool, len(workspace.tools))
	for index, tool := range workspace.tools {
		execute := tool.Execute
		isSubagent := workspace.subagents[tool.Definition.Name]
		tools[index] = tool
		tools[index].Execute = func(ctx context.Context, arguments json.RawMessage) (aiprot.ToolResult, error) {
			if err := ctx.Err(); err != nil {
				return aiprot.ToolResult{}, err
			}
			if err := workspace.history.append(protocol.ToolStarted, workspace.history.runID(), protocol.EventData{ToolCallID: currentCallID}); err != nil {
				return aiprot.ToolResult{}, err
			}
			if isSubagent {
				if delegations == maxDelegationsPerTurn {
					result := aiprot.TextToolResult(fmt.Sprintf("Status: delegation_limit\nThis turn has used its %d subagent delegations.", maxDelegationsPerTurn))
					result.IsError = true
					return result, nil
				}
				delegations++
			}
			return execute(ctx, arguments)
		}
	}
	hooks := workspace.options.Hooks
	onStart, onToolStart, onToolEnd := hooks.OnRunStart, hooks.OnToolStart, hooks.OnToolEnd
	onSteering := hooks.OnSteering
	hooks.OnRunStart = func(ctx context.Context, info loopprot.RunStartInfo) error {
		if !workspace.options.DisableTurnTrace {
			workspace.history.trace.start(workspace.root, info)
		}
		var start protocol.EventData
		if len(workspace.history.messages) == 0 {
			start.SystemPrompt = workspace.system
		}
		if err := workspace.history.append(protocol.RunStarted, info.RunID, start); err != nil {
			return err
		}
		message := aiprot.TextMessage(aiprot.RoleUser, prompt)
		if err := workspace.history.append(protocol.UserMessage, info.RunID, protocol.EventData{Message: &message}); err != nil {
			return err
		}
		if onStart != nil {
			return onStart(ctx, info)
		}
		return nil
	}
	hooks.OnToolStart = func(ctx context.Context, info loopprot.ToolStartInfo) error {
		currentCallID = info.Call.ID
		if onToolStart != nil {
			return onToolStart(ctx, info)
		}
		return nil
	}
	hooks.OnToolEnd = func(ctx context.Context, info loopprot.ToolEndInfo) error {
		message := resultMessage(info.Result)
		if err := workspace.history.append(protocol.ToolResult, info.RunID, protocol.EventData{Message: &message}); err != nil {
			return err
		}
		if onToolEnd != nil {
			return onToolEnd(ctx, info)
		}
		return nil
	}
	hooks.OnSteering = func(ctx context.Context, info loopprot.SteeringInfo) error {
		if onSteering != nil {
			snapshot := info.Clone()
			if err := onSteering(ctx, snapshot); err != nil {
				return err
			}
		}
		workspace.turnPrompts = append(workspace.turnPrompts, info.Message.Text())
		return workspace.history.append(protocol.UserMessage, info.RunID, protocol.EventData{Message: &info.Message})
	}
	var confirmCompression compressionprot.ConfirmToolResultCompressionFunc
	if workspace.options.AskUser != nil {
		confirmCompression = workspace.confirmToolResultCompression
	}
	config := workspace.runtimeConfig(model)
	config.LoopMode = runtimeprot.LoopMode(options.Mode)
	config.Compression = compressionConfig
	runtime, err := engine.New(runtimeprot.Options{
		Config: config, Provider: workspace.provider, ModelHooks: workspace.modelHooks, Tools: tools,
		ConfirmTool: workspace.confirm, Hooks: hooks, ConfirmToolResultCompression: confirmCompression,
	})
	if err != nil {
		return result, err
	}
	turn, err := runtime.Execute(runCtx, runtimeprot.Request{
		Prompt: prompt, State: runtimeprot.State{Messages: workspace.modelHistory()}, Steering: options.Steering,
	})
	result = turn.Run
	if runID := workspace.history.runID(); runID != "" {
		if recoveryErr := workspace.history.completePending(workspace.options.Warn); recoveryErr != nil {
			return result, errors.Join(err, recoveryErr)
		}
		data := protocol.EventData{StopReason: result.StopReason}
		if err != nil {
			data.Error = historyError(err)
			if result.StopReason != loopprot.StopWithdrawn {
				data.StopReason = loopprot.StopError
				data.Cancelled = cancelled(err)
			}
		}
		if endErr := workspace.history.append(protocol.RunEnded, runID, data); endErr != nil {
			return result, errors.Join(err, endErr)
		}
		if err == nil && result.StopReason == loopprot.StopNatural {
			err = workspace.saveContextCheckpoint(runID, turn.State.Messages)
		} else if data.Cancelled && workspace.lastInput != nil {
			// The loop may omit a failed step from ContextMessages. Recover the
			// committed suffix, including any repaired tool batch, exactly once.
			messages := append(workspace.lastInput, workspace.history.snapshotAfter(workspace.lastInputCount)...)
			err = errors.Join(err, workspace.saveContextCheckpoint(runID, messages[1:]))
		}
	}
	return result, err
}

func cancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (workspace *Workspace) confirmToolResultCompression(ctx context.Context, info compressionprot.ToolResultCompressionInfo) (bool, error) {
	question := fmt.Sprintf("The result of %q has about %d tokens. The next request is estimated at %d tokens with a %d-token window. Summarize this tool result with one extra model call?",
		info.ToolName, info.OriginalTokens, info.ContextTokens, info.ContextWindow)
	if info.SummarizesExcerptOnly {
		question += " The summary model can fit only an excerpt of this result."
	}
	const withdraw = "Withdraw this turn"
	question += " No stops here and keeps this turn in the conversation. Withdraw removes the whole turn from the conversation. Audit logs and tool side effects remain."
	answer, err := workspace.options.AskUser(ctx, toolsprot.UserQuestion{Question: question, Choices: []string{"Yes", "No", withdraw}})
	if err != nil {
		return false, err
	}
	answer = strings.TrimSpace(answer)
	if strings.EqualFold(answer, withdraw) || strings.EqualFold(answer, "withdraw") || answer == "3" || answer == "撤回" {
		return false, &loopprot.WithdrawTurnError{}
	}
	return strings.EqualFold(answer, "yes") || strings.EqualFold(answer, "y"), nil
}

func (workspace *Workspace) confirm(ctx context.Context, info loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
	if err := errors.Join(ctx.Err(), workspace.history.healthy()); err != nil {
		return loopprot.ToolConfirmationDecision{}, err
	}
	switch workspace.options.Approval {
	case protocol.ApprovalAll:
		return loopprot.ToolConfirmationDecision{Approved: true}, nil
	case "", protocol.ApprovalWrites:
		// Only locally registered read-only tools bypass confirmation.
		if workspace.readOnly[info.Call.Name] {
			return loopprot.ToolConfirmationDecision{Approved: true}, nil
		}
	case protocol.ApprovalAuto:
		decision, err := workspace.policy.Review(ctx, info, workspace.guardian, workspace.config, workspace.root, workspace.turnPrompts)
		if err == nil {
			return decision, nil
		}
		if fatal := errors.Join(ctx.Err(), workspace.history.healthy()); fatal != nil {
			return loopprot.ToolConfirmationDecision{}, fatal
		}
		workspace.warn("Guardian review unavailable. Manual approval required.")
	}
	if workspace.options.ConfirmTool == nil {
		return loopprot.ToolConfirmationDecision{Reason: "no approval callback supplied"}, nil
	}
	return workspace.options.ConfirmTool(ctx, info)
}

// History returns messages since the latest reset, excluding withdrawn turns. During
// execution it may include a tool batch whose results are still pending.
func (workspace *Workspace) History() []aiprot.Message { return workspace.history.snapshot() }

func (workspace *Workspace) Reset(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	workspace.mu.Lock()
	defer workspace.mu.Unlock()
	if err := workspace.ready(); err != nil {
		return err
	}
	if err := workspace.history.append(protocol.ContextReset, "", protocol.EventData{}); err != nil {
		return err
	}
	workspace.checkpoint = nil
	workspace.checkpointErr = workspace.removeContextCheckpoint()
	return workspace.checkpointErr
}

func (workspace *Workspace) ready() error {
	if workspace.closed {
		return fmt.Errorf("workspace is closed")
	}
	if workspace.runDone != nil {
		return fmt.Errorf("workspace is executing a turn")
	}
	if err := workspace.lifetime.Err(); err != nil {
		return err
	}
	return errors.Join(workspace.history.healthy(), workspace.compressionLog.poison)
}

// Close is idempotent and safe to call concurrently, but must not be invoked
// synchronously from execution hooks (it waits for that execution to finish).
func (workspace *Workspace) Close() error {
	workspace.closeOnce.Do(func() {
		workspace.mu.Lock()
		workspace.closed = true
		if workspace.runCancel != nil {
			workspace.runCancel()
		}
		done := workspace.runDone
		workspace.mu.Unlock()
		if done != nil {
			<-done
		}
		if workspace.runtime != nil {
			workspace.closeErr = errors.Join(workspace.closeErr, workspace.runtime.Close())
		}
		if workspace.stopLifetime != nil {
			workspace.stopLifetime()
		}
		if workspace.history != nil {
			workspace.closeErr = errors.Join(workspace.closeErr, workspace.history.file.Close())
		}
		if workspace.compressionLog.file != nil {
			workspace.closeErr = errors.Join(workspace.closeErr, workspace.compressionLog.file.Close())
		}
		if workspace.lock != nil {
			workspace.closeErr = errors.Join(workspace.closeErr, workspace.lock.Close())
		}
	})
	return workspace.closeErr
}

func (workspace *Workspace) warn(message string) {
	if workspace.options.Warn != nil {
		workspace.options.Warn(message)
	}
}

func workspaceProvider(config protocol.Config, provider aiprot.Provider) (aiprot.Provider, error) {
	if provider != nil {
		return provider, nil
	}
	key := ""
	if config.APIKeyEnv != "" {
		key = os.Getenv(config.APIKeyEnv)
	} else {
		key = os.Getenv("AGENT_LLM_TOKEN")
		if key == "" {
			key = os.Getenv("AGENT_LLM_API_KEY")
		}
	}
	return openai.New(openai.Config{
		BaseURL: config.BaseURL, APIKey: key, APIType: openai.APIType(config.APIType),
		Retry: openai.RetryPolicy{MaxRetries: *config.ModelMaxRetries},
	})
}

// runtimeConfig projects the resolved local settings into a single turn.
// The local lifetime already supplies the deadline, including hook cleanup.
func (workspace *Workspace) runtimeConfig(model string) runtimeprot.Config {
	config := workspace.config.Runtime()
	config.Model, config.SystemPrompt = model, workspace.system
	config.TurnTimeoutSeconds = 0
	return config
}
