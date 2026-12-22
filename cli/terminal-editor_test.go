package cli

import (
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

func TestPromptFrameStatesAndResize(t *testing.T) {
	for _, test := range []struct {
		state promptState
		title string
		color string
	}{
		{promptReady, "Ready", "\x1b[92m"},
		{promptWorking, "Working", "\x1b[94m"},
		{promptThinking, "Thinking", "\x1b[94m"},
		{promptApproval, "Awaiting approval", "\x1b[93m"},
		{promptQuestion, "Awaiting answer", "\x1b[93m"},
		{promptError, "Error", "\x1b[91m"},
	} {
		t.Run(test.title, func(t *testing.T) {
			model := &promptModel{state: test.state, width: 80, height: 24}
			for _, width := range []int{80, 12} {
				model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				lines := strings.Split(model.View().Content, "\n")
				if len(lines) != 3 {
					t.Fatalf("expected three rows, got %q", lines)
				}
				for _, line := range []string{lines[0], lines[2]} {
					if !strings.HasPrefix(line, test.color) || !strings.HasSuffix(line, "\x1b[0m") {
						t.Fatalf("wrong color in frame: %q", line)
					}
					plain := strings.TrimSuffix(strings.TrimPrefix(line, test.color), "\x1b[0m")
					if utf8.RuneCountInString(plain) != width {
						t.Fatalf("frame width != %d: %q", width, plain)
					}
				}
				if title := test.title[:min(len(test.title), width-3)]; !strings.Contains(lines[0], title) {
					t.Fatalf("missing state title %q", title)
				}
			}
			model.Update(dismissPrompt{})
			if content := model.View().Content; content != "" {
				t.Fatalf("dismissed state remained visible: %q", content)
			}
		})
	}
}
