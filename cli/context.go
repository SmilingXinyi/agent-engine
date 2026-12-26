package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/charmbracelet/x/term"
)

var contextCategories = []struct{ key, label, color string }{
	{"system", "System", "34"}, {"toolDefinitions", "Tool definitions", "35"},
	{"skills", "Skills", "33"}, {"conversation", "Conversation", "32"},
	{"reasoning", "Reasoning", "36"}, {"toolCalls", "Tool calls", "94"},
	{"toolResults", "Tool results", "91"}, {"summary", "Summary", "95"},
	{"outputSchema", "Output schema", "96"}, {"overhead", "Overhead", "90"},
}

func printContext(output io.Writer, usage compressionprot.ContextBreakdown, detail bool) {
	file := outputFile(output)
	colored := file != nil && term.IsTerminal(file.Fd()) && os.Getenv("TERM") != "dumb" && os.Getenv("NO_COLOR") == ""
	fmt.Fprintf(output, "[context] estimated %d", usage.Total)
	if usage.WindowPercent != nil {
		fmt.Fprintf(output, " / %d · %.1f%%", usage.ContextWindow, *usage.WindowPercent)
	}
	fmt.Fprintln(output)
	if usage.Total <= 0 {
		return
	}
	fmt.Fprint(output, "  ")
	for _, item := range contextCategories {
		value := usage.Categories[item.key]
		if value == 0 {
			continue
		}
		blocks := max(1, value*32/usage.Total)
		if colored {
			fmt.Fprintf(output, "\x1b[%sm%s\x1b[0m", item.color, strings.Repeat("█", blocks))
		} else {
			fmt.Fprint(output, strings.Repeat("#", blocks))
		}
	}
	fmt.Fprintln(output)
	if !detail {
		return
	}
	for _, item := range contextCategories {
		value := usage.Categories[item.key]
		if value == 0 {
			continue
		}
		if colored {
			fmt.Fprintf(output, "\x1b[%sm", item.color)
		}
		fmt.Fprintf(output, "  %-20s %7d · %5.1f%%", item.label, value, float64(value)*100/float64(usage.Total))
		if colored {
			fmt.Fprint(output, "\x1b[0m")
		}
		fmt.Fprintln(output)
	}
}
