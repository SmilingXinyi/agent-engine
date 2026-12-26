// Package cli provides commands and inline terminal interaction for workspace.
package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"sync"

	cliprot "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (writer *lockedWriter) Write(content []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.writer.Write(content)
}

// version is set by the release build from the CLI tag.
var version = "dev"

const usage = `Usage:
  agent-engine init [directory]
  agent-engine configure [directory]
  agent-engine rpc [directory]
  agent-engine exec [--json] [directory]
  agent-engine chat [-c] [--approval writes|all|auto] [--verbose] [directory]
  agent-engine -c [directory]
  agent-engine --version
  agent-engine help [command]

init creates YAML templates. configure proposes project-specific configuration.
Approval: writes asks before changes, all skips approval, auto reviews Shell and high-risk calls.
Use -c to show saved conversation history before chatting.`

// Run dispatches CLI commands. Commands that read Options.Input own and close it.
func Run(ctx context.Context, args []string, options cliprot.Options) error {
	if err := options.Validate(); err != nil {
		return err
	}
	input, output, signals := options.Input, options.Output, options.Signals
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "-h", "--help", "help":
		if args[0] == "help" && len(args) == 2 {
			return Run(ctx, []string{args[1], "-h"}, options)
		}
		if len(args) != 1 {
			return errors.New(usage)
		}
		_, err := fmt.Fprintln(output, usage)
		return err
	case "-c":
		args = append([]string{"chat"}, args...)
	case "--version":
		if len(args) != 1 {
			return errors.New("--version does not accept arguments")
		}
		_, err := fmt.Fprintln(output, version)
		return err
	}
	command := args[0]
	if command != "init" && command != "chat" && command != "configure" && command != "rpc" && command != "exec" {
		return fmt.Errorf("unknown command %q; use agent-engine help", command)
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(output)
	var help bytes.Buffer
	if command == "rpc" || command == "exec" {
		// main reports parse failures on stderr. Keep stdout machine-readable.
		flags.SetOutput(&help)
	}
	flags.Usage = func() {
		output := flags.Output()
		if command == "chat" || command == "exec" {
			fmt.Fprintf(output, "Usage: agent-engine %s [options] [directory]\n", command)
		} else {
			fmt.Fprintf(output, "Usage: agent-engine %s [directory]\n", command)
		}
		switch command {
		case "rpc":
			fmt.Fprintln(output, "Run a JSON-RPC session over stdin/stdout. Send initialize first. EOF closes the workspace.")
		case "exec":
			fmt.Fprintln(output, "Read one prompt from stdin to EOF. Calls requiring approval are denied.")
			flags.PrintDefaults()
		case "init":
			fmt.Fprintln(output, "Create workspace templates and select built-in tools in an interactive terminal.")
		case "configure":
			fmt.Fprintln(output, "Generate, preview, and approve project-specific workspace configuration.")
		case "chat":
			flags.PrintDefaults()
		}
	}
	var approval string
	var resume, verbose, jsonOutput bool
	if command == "exec" {
		flags.BoolVar(&jsonOutput, "json", false, "print one structured turn result")
	}
	if command == "chat" {
		flags.StringVar(&approval, "approval", "writes", "writes asks before changes, all skips approval, auto reviews Shell and high-risk calls")
		flags.BoolVar(&resume, "c", false, "show saved conversation before accepting a new prompt")
		flags.BoolVar(&verbose, "verbose", false, "show tool details and model usage")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = help.WriteTo(output)
			return err
		}
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("expected at most one workspace directory; put flags before the directory")
	}
	directory := "."
	if flags.NArg() == 1 {
		directory = flags.Arg(0)
	}
	switch command {
	case "rpc", "exec":
		return runMachine(ctx, command, directory, jsonOutput, options)
	case "init":
		return initialize(ctx, directory, input, output, signals)
	case "configure":
		return configure(ctx, directory, input, output, signals)
	}
	mode := protocol.ApprovalMode(approval)
	if err := mode.Validate(); err != nil {
		return err
	}
	if mode == protocol.ApprovalAll {
		fmt.Fprintln(output, "[workspace] --approval all skips confirmation for every enabled tool, including Shell and MCP.")
	}
	writer := &lockedWriter{writer: output}
	return chat(ctx, directory, protocol.OpenOptions{
		Approval: mode,
		Warn:     func(message string) { fmt.Fprintln(writer, "[workspace]", message) },
	}, input, writer, signals, chatDisplayOptions{resume: resume, verbose: verbose})
}
