package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"github.com/knz/bubbline"
)

func initialize(ctx context.Context, directory string, input io.ReadCloser, output io.Writer, signals <-chan os.Signal) error {
	var options protocol.InitOptions
	var prompts *chatInput
	defer func() {
		if prompts != nil {
			prompts.Close()
		}
	}()
	if interactiveOutput(input, output) != nil {
		options.SelectBuiltinTools = func(groups []protocol.BuiltinToolGroup) (map[string]toolsprot.ToolConfig, error) {
			prompts = newChatInput(input, output)
			return selectBuiltinTools(ctx, groups, prompts, output, signals)
		}
	}
	if err := workspace.InitWithOptions(directory, options); err != nil {
		return err
	}
	_, err := fmt.Fprintln(output, "Workspace initialized. Add .agents/state/ to your version-control ignore rules.\nExport AGENT_LLM_MODEL and AGENT_LLM_BASE_URL, then run agent-engine configure or chat.")
	return err
}

func selectBuiltinTools(ctx context.Context, groups []protocol.BuiltinToolGroup, prompts *chatInput, output io.Writer, signals <-chan os.Signal) (map[string]toolsprot.ToolConfig, error) {
	var names []string
	settings := make(map[string]toolsprot.ToolConfig)
	for _, group := range groups {
		for _, tool := range group.Tools {
			names = append(names, tool.Name)
			settings[tool.Name] = tool.Default
		}
	}
	if _, err := fmt.Fprintln(output, "Select built-in tools. Enter numbers to toggle, or press Enter to save."); err != nil {
		return nil, err
	}
	for {
		var menu strings.Builder
		number := 0
		for _, group := range groups {
			fmt.Fprintln(&menu, group.Label)
			for _, tool := range group.Tools {
				number++
				mark := "x"
				if settings[tool.Name].Disabled {
					mark = " "
				}
				fmt.Fprintf(&menu, "  %d. [%s] %s\n", number, mark, tool.Name)
			}
		}
		if _, err := io.WriteString(output, menu.String()); err != nil {
			return nil, err
		}
		answer, err := readIdle(ctx, prompts, signals, "Toggle tools: ", false, promptQuestion)
		if errors.Is(err, io.EOF) || errors.Is(err, bubbline.ErrInterrupted) {
			return nil, errors.New("workspace initialization canceled")
		}
		if err != nil {
			return nil, err
		}
		fields := strings.Fields(answer)
		if len(fields) == 0 {
			return settings, nil
		}
		toggles := make(map[string]bool)
		for _, field := range fields {
			number, err := strconv.Atoi(field)
			if err != nil || number < 1 || number > len(names) {
				toggles = nil
				break
			}
			toggles[names[number-1]] = true
		}
		if toggles == nil {
			if _, err := fmt.Fprintf(output, "Enter tool numbers from 1 to %d, separated by spaces.\n", len(names)); err != nil {
				return nil, err
			}
			continue
		}
		for name := range toggles {
			settings[name] = toolsprot.ToolConfig{Disabled: !settings[name].Disabled}
		}
	}
}
