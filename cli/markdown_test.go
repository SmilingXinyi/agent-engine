package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestAssistantMarkdown(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	source := "# 标题\n\n**重点**\n\n| 名称 | 内容 |\n| --- | --- |\n| 中文 | 示例 |\n\n```go\nfmt.Println(\"你好\")\n```"
	rendered := assistantMarkdown(source, 80)
	for _, want := range []string{"标题", "重点", "名称", "中文", "你好"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("missing %q in %q", want, rendered)
		}
	}
	if strings.Contains(rendered, "**重点**") {
		t.Errorf("markdown was not rendered: %q", rendered)
	}
	if got := assistantMarkdown(source, 0); got != source {
		t.Errorf("redirected output changed: %q", got)
	}
	if got := assistantMarkdown(source, 12); got != source {
		t.Errorf("narrow output changed: %q", got)
	}
	var output bytes.Buffer
	if markdownWidth(&output) != 0 {
		t.Fatal("redirected output treated as terminal")
	}
}

func TestMarkdownControlCharacters(t *testing.T) {
	input := "hello\x1b]52;c;AAAA\a &#27;[2J"
	rendered := assistantMarkdown(input, 80)
	if strings.Contains(rendered, "\x1b]") || strings.Contains(rendered, "\x1b[2J") || strings.ContainsRune(rendered, '\a') {
		t.Fatalf("unsafe terminal sequence: %q", rendered)
	}
	if got := safeMarkdownOutput("\x1b[31mred\x1b[0m\x1b]52;c;abc\a"); !strings.HasPrefix(got, "\x1b[31mred\x1b[0m") || strings.Contains(got, "\x1b]") {
		t.Fatalf("unexpected sanitization: %q", got)
	}
}
