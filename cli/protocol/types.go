// Package protocol defines command runtime dependencies.
package protocol

import (
	"io"
	"os"
)

// Options supplies streams and an optional signal channel. The caller registers
// signals; nil Signals disables signal-channel handling. Interactive commands
// own and close Input when used. Output remains caller-owned.
type Options struct {
	Input   io.ReadCloser
	Output  io.Writer
	Signals <-chan os.Signal
}
