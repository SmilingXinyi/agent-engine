package cli

import (
	"bytes"
	"strings"
	"testing"

	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

func TestContextCommandDuringTurnDoesNotBecomeSteering(t *testing.T) {
	var output bytes.Buffer
	turns := chatTurns{output: &output}
	steering := new(loopprot.Steering)
	var late []string
	turns.activeInput(steering, inputLine{text: "/context"}, &late, func() {})
	if len(steering.Unapplied()) != 0 || len(late) != 0 || !strings.Contains(output.String(), "available after the turn") {
		t.Fatalf("context command was not deferred: %q", output.String())
	}
}

func TestPrintContextPlainOutput(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var output bytes.Buffer
	percent := 25.0
	printContext(&output, compressionprot.ContextBreakdown{
		Total: 100, ContextWindow: 400, WindowPercent: &percent,
		Categories: map[string]int{"skills": 20, "toolDefinitions": 80},
	}, true)
	got := output.String()
	for _, text := range []string{"100 / 400", "25.0%", "Skills", "Tool definitions", "20.0%", "80.0%"} {
		if !strings.Contains(got, text) {
			t.Fatalf("missing %q in %q", text, got)
		}
	}
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("unexpected ANSI color: %q", got)
	}
}
