package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/SmilingXinyi/agent-engine/cli"
	"github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/joho/godotenv"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if err := godotenv.Load(".env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		var pathError *os.PathError
		if errors.As(err, &pathError) {
			return fmt.Errorf("load .env: %w", err)
		}
		// Parse errors may contain values from the file.
		return errors.New("invalid .env syntax")
	}

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return cli.Run(context.Background(), args, protocol.Options{Input: os.Stdin, Output: os.Stdout, Signals: signals})
}
