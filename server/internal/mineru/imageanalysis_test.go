package mineru

import (
	"strings"
	"testing"
)

func TestSanitizeImageAnalysisOutputDropsRepetitionLoop(t *testing.T) {
	content := "table recognition 30%\nmodel temperature\n" + strings.Repeat("100%\n", 100)
	got, degenerate := SanitizeImageAnalysisOutput(content)
	if !degenerate {
		t.Fatal("expected a repetition loop to be detected")
	}
	if got != "" {
		t.Errorf("degenerate content = %q, want empty", got)
	}
}

func TestSanitizeImageAnalysisOutputKeepsStructuredTable(t *testing.T) {
	content := "<details>\n<summary>bar</summary>\n\n| x | y |\n| --- | --- |\n" +
		strings.Repeat("| 100% | 1 |\n", 100) + "</details>"
	got, degenerate := SanitizeImageAnalysisOutput(content)
	if degenerate {
		t.Fatal("structured table output must not be treated as degeneration")
	}
	if got != content {
		t.Errorf("content changed: %q", got)
	}
}

func TestSanitizeImageAnalysisOutputKeepsNormalText(t *testing.T) {
	content := "Fig. 1. A normal image description.\nIt has two lines of text."
	got, degenerate := SanitizeImageAnalysisOutput(content)
	if degenerate {
		t.Fatal("normal text must not be treated as degeneration")
	}
	if got != content {
		t.Errorf("content = %q, want unchanged", got)
	}
}
