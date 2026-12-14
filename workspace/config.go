package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	agentskill "github.com/SmilingXinyi/agent-engine/agent-skill"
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
	legacyMCPConfigName = "mcp.yaml"
	promptName          = "prompt.md"
)

var configTemplates = []struct{ name, content string }{
	{workspaceConfigName, `model: "" # Required here or via AGENT_MODEL / AGENT_LLM_MODEL.
baseURL: "" # Required here or via AGENT_LLM_BASE_URL for the built-in provider.
apiType: chat_completions # chat_completions or responses_api
apiKeyEnv: "" # Falls back to AGENT_LLM_TOKEN, then AGENT_LLM_API_KEY.
reasoningEffort: "" # Use the provider's default reasoning settings.
providerOptions: {}
loopMode: single # single or dual
modelMaxRetries: 2
maxSteps: 200
maxHistoryRounds: 64
turnTimeoutSeconds: 0 # No workspace-imposed turn deadline.
disableCompression: false
compression:
  contextWindow: 32768 # Estimated tokens.
  triggerPercent: 75
  toolResultTokens: 1024
  keepRecentRounds: 4
  maxRecentRounds: 8
  summaryModel: "" # Use the conversation model.
  summaryProviderOptions: {}
`},
	{toolsConfigName, fmt.Sprintf(`# Enable tools explicitly. ask_user requires interactive input from the host.
builtinTools:
  read_file: {disabled: false}
  list_directory: {disabled: false}
  write_file: {disabled: false}
  apply_patch: {disabled: false}
  shell: {disabled: false}
  ask_user: {disabled: true}
filesystem:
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
		toolsprot.DefaultMaxEntries, toolsprot.DefaultTimeoutSeconds, toolsprot.DefaultMaxOutputBytes)},
	{mcpConfigName, `{
  "mcpServers": {}
}
`},
	{promptName, ""},
}

// Init creates a workspace without overwriting existing configuration. The
// target project directory must already exist. No providers or tools are run.
func Init(directory string) (err error) {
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
	mcpName, err := workspaceMCPConfigName(agents)
	if err != nil {
		return err
	}
	// Check legacy files before creating templates that would shadow them.
	for _, name := range []string{workspaceConfigName, toolsConfigName} {
		if _, err := protocol.ReadYAMLConfig(filepath.Join(agents, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, config := range configTemplates {
		if config.name == mcpConfigName && mcpName == legacyMCPConfigName {
			continue
		}
		path := filepath.Join(agents, config.name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, writeErr := file.WriteString(config.content)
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

func loadResources(root, instructions string, askUser toolsprot.AskUserFunc) ([]loopprot.Tool, mcpprot.Config, string, error) {
	agents := filepath.Join(root, ".agents")
	content, err := protocol.ReadYAMLConfig(filepath.Join(agents, toolsConfigName))
	if err != nil {
		return nil, mcpprot.Config{}, "", err
	}
	tools, err := buildTools(root, content, askUser)
	if err != nil {
		return nil, mcpprot.Config{}, "", fmt.Errorf("%s: %w", toolsConfigName, err)
	}
	mcpName, err := workspaceMCPConfigName(agents)
	if err != nil {
		return nil, mcpprot.Config{}, "", err
	}
	mcpPath := filepath.Join(agents, mcpName)
	mcpConfig := mcpprot.Config{Servers: map[string]mcpprot.ServerConfig{}}
	content, err = os.ReadFile(mcpPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, mcpConfig, "", err
	}
	if err == nil {
		mcpConfig, err = decodeMCPConfig(mcpName, content)
		if err != nil {
			return nil, mcpConfig, "", fmt.Errorf("%s: %w", mcpPath, err)
		}
	}
	bindMCPPaths(mcpConfig, root)
	skills, err := agentskill.Load(filepath.Join(agents, "skills"))
	if err != nil {
		return nil, mcpConfig, "", err
	}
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

func workspaceMCPConfigName(agents string) (string, error) {
	for _, name := range []string{mcpConfigName, legacyMCPConfigName} {
		path := filepath.Join(agents, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("configuration must be a regular file: %s", path)
		}
		return name, nil
	}
	return mcpConfigName, nil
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

func decodeMCPConfig(name string, content []byte) (mcpprot.Config, error) {
	if name == mcpConfigName {
		return mcpprot.ParseConfig(string(content))
	}
	var config mcpprot.Config
	if err := protocol.DecodeYAML(content, &config); err != nil {
		return config, err
	}
	if config.Servers == nil {
		return config, fmt.Errorf("expected an mcpServers mapping")
	}
	return config, config.Validate()
}
