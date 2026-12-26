package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	agentskill "github.com/SmilingXinyi/agent-engine/agent-skill"
	skillprot "github.com/SmilingXinyi/agent-engine/agent-skill/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	aitools "github.com/SmilingXinyi/agent-engine/ai-tools"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	mcpprot "github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

const (
	workspaceConfigName = "workspace.yaml"
	toolsConfigName     = "tools.yaml"
	mcpConfigName       = "mcp.json"
	promptName          = "prompt.md"
)

var configTemplates = []struct{ name, content string }{
	{workspaceConfigName, `model: "" # Required here or via AGENT_MODEL / AGENT_LLM_MODEL.
baseURL: "" # From AGENT_LLM_BASE_URL or a built-in model preset when empty.
apiType: "" # chat_completions (default) or responses_api
apiKeyEnv: "" # Falls back to AGENT_LLM_TOKEN, then AGENT_LLM_API_KEY.
maxOutputTokens: null # Optional output budget for each model request.
reasoningEffort: "" # Use the provider's default reasoning settings.
providerOptions: {}
loopMode: single # single or dual
modelMaxRetries: 2
maxSteps: 200
maxHistoryRounds: 64
turnTimeoutSeconds: 0 # No workspace-imposed turn deadline.
disableCompression: false
compression: null # Use the model preset's context window or the 32768-token workspace default.
`},
	{toolsConfigName, toolsConfigTemplate(nil)},
	{mcpConfigName, `{
  "mcpServers": {}
}
`},
	{promptName, ""},
}

func builtinToolGroups() []protocol.BuiltinToolGroup {
	return []protocol.BuiltinToolGroup{
		{Label: "File operations", Tools: []protocol.BuiltinToolOption{
			{Name: toolsprot.ReadFile},
			{Name: toolsprot.ListDirectory},
			{Name: toolsprot.WriteFile},
			{Name: toolsprot.ApplyPatch},
		}},
		{Label: "Command execution", Tools: []protocol.BuiltinToolOption{
			{Name: toolsprot.Shell},
		}},
		{Label: "User interaction", Tools: []protocol.BuiltinToolOption{
			{Name: toolsprot.AskUser, Default: toolsprot.ToolConfig{Disabled: true}},
		}},
	}
}

func toolsConfigTemplate(overrides map[string]toolsprot.ToolConfig) string {
	var config strings.Builder
	config.WriteString("# Enable tools explicitly. ask_user requires interactive input from the host.\nbuiltinTools:\n")
	for _, group := range builtinToolGroups() {
		fmt.Fprintf(&config, "  # %s\n", group.Label)
		for _, tool := range group.Tools {
			setting, overridden := overrides[tool.Name]
			if !overridden {
				setting = tool.Default
			}
			fmt.Fprintf(&config, "  %s: {disabled: %t}\n", tool.Name, setting.Disabled)
		}
	}
	fmt.Fprintf(&config, `filesystem:
  root: "." # The workspace root.
  maxReadBytes: %d
  maxWriteBytes: %d
  maxPatchBytes: %d
  maxEntries: %d
shell:
  dir: "." # The initial working directory is the workspace root.
  executable: sh
  timeoutSeconds: %d
  maxOutputBytes: %d
`, toolsprot.DefaultMaxReadBytes, toolsprot.DefaultMaxWriteBytes, toolsprot.DefaultMaxPatchBytes,
		toolsprot.DefaultMaxEntries, toolsprot.DefaultTimeoutSeconds, toolsprot.DefaultMaxOutputBytes)
	return config.String()
}

// Init creates a workspace without overwriting existing configuration. The
// target project directory must already exist. No providers or tools are run.
func Init(directory string) error {
	return InitWithOptions(directory, protocol.InitOptions{})
}

// InitWithOptions allows the caller to select built-in tools during Init.
func InitWithOptions(directory string, options protocol.InitOptions) (err error) {
	root, err := projectRoot(directory)
	if err != nil {
		return err
	}
	agents := filepath.Join(root, ".agents")
	for _, path := range []string{agents, filepath.Join(agents, "skills"), filepath.Join(agents, subagentsDirectory)} {
		if err := ensureDirectory(path); err != nil {
			return err
		}
	}
	lock, err := lockWorkspace(root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := regularOrMissing(filepath.Join(agents, mcpConfigName)); err != nil {
		return err
	}
	// Check legacy files before creating templates that would shadow them.
	var selectedTools map[string]toolsprot.ToolConfig
	for _, name := range []string{workspaceConfigName, toolsConfigName} {
		_, err := protocol.ReadYAMLConfig(filepath.Join(agents, name))
		missing := errors.Is(err, os.ErrNotExist)
		if err != nil && !missing {
			return err
		}
		if name == toolsConfigName && missing && options.SelectBuiltinTools != nil {
			selectedTools, err = options.SelectBuiltinTools(builtinToolGroups())
			if err != nil {
				return err
			}
			if err := (toolsprot.Config{BuiltinTools: selectedTools}).Validate(); err != nil {
				return err
			}
		}
	}
	for _, config := range configTemplates {
		path := filepath.Join(agents, config.name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		content := config.content
		if config.name == toolsConfigName && len(selectedTools) > 0 {
			content = toolsConfigTemplate(selectedTools)
		}
		_, writeErr := file.WriteString(content)
		if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
			return err
		}
	}
	return syncDirectory(agents)
}

func projectRoot(directory string) (string, error) {
	if directory == "" {
		directory = "."
	}
	root, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace root must be a directory")
	}
	return root, nil
}

func ensureDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace metadata directory must not be a symlink: %s", path)
	}
	return nil
}

func lockWorkspace(root string) (*os.File, error) {
	state := filepath.Join(root, ".agents", "state")
	if err := ensureDirectory(state); err != nil {
		return nil, err
	}
	lock, err := acquireLock(filepath.Join(state, "workspace.lock"))
	if err != nil {
		return nil, fmt.Errorf("lock workspace %s: %w", root, err)
	}
	return lock, nil
}

func loadResources(root, instructions string, askUser toolsprot.AskUserFunc, builtinSkills ...skillprot.Skill) ([]loopprot.Tool, mcpprot.Config, string, error) {
	return loadResourcesWithListing(root, instructions, askUser, nil, builtinSkills...)
}

func loadResourcesWithListing(root, instructions string, askUser toolsprot.AskUserFunc, listingOut *string, builtinSkills ...skillprot.Skill) ([]loopprot.Tool, mcpprot.Config, string, error) {
	agents := filepath.Join(root, ".agents")
	content, err := protocol.ReadYAMLConfig(filepath.Join(agents, toolsConfigName))
	if err != nil {
		return nil, mcpprot.Config{}, "", err
	}
	tools, err := buildTools(root, content, askUser)
	if err != nil {
		return nil, mcpprot.Config{}, "", fmt.Errorf("%s: %w", toolsConfigName, err)
	}
	mcpPath := filepath.Join(agents, mcpConfigName)
	if err := regularOrMissing(mcpPath); err != nil {
		return nil, mcpprot.Config{}, "", err
	}
	mcpConfig, err := mcpprot.LoadConfig(mcpPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, mcpConfig, "", err
	}
	bindMCPPaths(mcpConfig, root)
	skills, err := agentskill.Load(filepath.Join(agents, "skills"))
	if err != nil {
		return nil, mcpConfig, "", err
	}
	skills = append(skills, builtinSkills...)
	if len(skills) > 0 {
		tool, err := agentskill.NewTool(skills)
		if err != nil {
			return nil, mcpConfig, "", err
		}
		tools = append(tools, tool)
	}
	prompt, err := os.ReadFile(filepath.Join(agents, promptName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, mcpConfig, "", fmt.Errorf("read workspace prompt: %w", err)
	}
	listing := agentskill.BuildListing(skills)
	if listingOut != nil {
		*listingOut = listing
	}
	contextParts := []string{}
	for _, part := range []string{string(prompt), instructions, listing} {
		if part != "" {
			contextParts = append(contextParts, part)
		}
	}
	return tools, mcpConfig, strings.Join(contextParts, "\n\n"), nil
}

func bindRoot(root string, configured *string) error {
	if *configured != "" {
		path := *configured
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if resolved != root {
			return fmt.Errorf("built-in tool directory must match workspace root: %s", path)
		}
	}
	*configured = root
	return nil
}

func buildTools(root string, content []byte, askUser toolsprot.AskUserFunc) ([]loopprot.Tool, error) {
	var config toolsprot.Config
	if err := protocol.DecodeYAML(content, &config); err != nil {
		return nil, err
	}
	if config.BuiltinTools == nil {
		return nil, fmt.Errorf("expected a builtinTools mapping")
	}
	config.Filesystem.ProtectedDirectories = []string{filepath.Join(".agents", "state")}
	for _, name := range config.EnabledNames() {
		switch name {
		case toolsprot.Shell:
			if err := bindRoot(root, &config.Shell.Dir); err != nil {
				return nil, err
			}
		case toolsprot.ReadFile, toolsprot.ListDirectory, toolsprot.WriteFile, toolsprot.ApplyPatch:
			if err := bindRoot(root, &config.Filesystem.Root); err != nil {
				return nil, err
			}
		}
	}
	return aitools.BuildWithDependencies(config, toolsprot.Dependencies{AskUser: askUser})
}

// LoadMCPConfig reads an MCP JSON file. For a file under .agents, stdio paths
// use the project root just as they do when opening a workspace. Other files
// retain the MCP runtime's ordinary working-directory rules.
func LoadMCPConfig(path string) (mcpprot.Config, error) {
	config, err := mcpprot.LoadConfig(path)
	if err != nil {
		return config, err
	}
	agents, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return config, err
	}
	if filepath.Base(agents) == ".agents" {
		bindMCPPaths(config, filepath.Dir(agents))
	}
	return config, nil
}

func bindMCPPaths(config mcpprot.Config, root string) {
	for name, server := range config.Servers {
		if server.Disabled || server.Command == "" {
			continue
		}
		if !filepath.IsAbs(server.Dir) {
			server.Dir = filepath.Join(root, server.Dir)
		}
		// Relative executable paths use the workspace root. Bare names use PATH.
		if strings.ContainsRune(server.Command, filepath.Separator) && !filepath.IsAbs(server.Command) {
			server.Command = filepath.Join(root, server.Command)
		}
		config.Servers[name] = server
	}
}
