package mdparse

import (
	"strings"
	"testing"

	"mineru/server/internal/result"
)

// find returns the i-th block; fatals if there are fewer.
func find(t *testing.T, blocks []result.Block, i int) result.Block {
	t.Helper()
	if i >= len(blocks) {
		t.Fatalf("blocks[%d] does not exist, got %d: %+v", i, len(blocks), blocks)
	}
	return blocks[i]
}

func TestParseATXHeading(t *testing.T) {
	blocks, warns := Parse("## 2. Methods", 0)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	b := find(t, blocks, 0)
	if b.Type != result.BlockHeading || b.Level != 2 {
		t.Errorf("got type=%s level=%d, want heading/2", b.Type, b.Level)
	}
	if b.Text != "2. Methods" {
		t.Errorf("Text = %q, want %q", b.Text, "2. Methods")
	}
	if b.ID != "p0-b0" || b.Order != 0 {
		t.Errorf("ID/Order = %s/%d, want p0-b0/0", b.ID, b.Order)
	}
}

func TestParseSetextHeading(t *testing.T) {
	blocks, _ := Parse("Title\n===", 1)
	b := find(t, blocks, 0)
	if b.Type != result.BlockHeading || b.Level != 1 || b.Text != "Title" {
		t.Errorf("got %+v, want heading/1/Title", b)
	}
	if b.ID != "p1-b0" {
		t.Errorf("ID = %q, want p1-b0", b.ID)
	}
	blocks, _ = Parse("Subtitle\n---", 0)
	b = find(t, blocks, 0)
	if b.Type != result.BlockHeading || b.Level != 2 {
		t.Errorf("setext --- : got %+v, want heading/2", b)
	}
}

func TestParseParagraphSoftWrap(t *testing.T) {
	// Western soft-wrap joins with a single space
	blocks, _ := Parse("hello\nworld", 0)
	if len(blocks) != 1 {
		t.Fatalf("want 1 block, got %d", len(blocks))
	}
	if got := blocks[0].Text; got != "hello world" {
		t.Errorf("Text = %q, want %q", got, "hello world")
	}
	// CJK soft-wrap joins without a space
	blocks, _ = Parse("\u3053\u3093\u306b\u3061\u306f\n\u3042\u308a\u304c\u3068\u3046", 0)
	if got := blocks[0].Text; got != "\u3053\u3093\u306b\u3061\u306f\u3042\u308a\u304c\u3068\u3046" {
		t.Errorf("CJK Text = %q, want %q", got, "\u3053\u3093\u306b\u3061\u306f\u3042\u308a\u304c\u3068\u3046")
	}
	// blank line separates paragraphs
	blocks, _ = Parse("para one\n\npara two", 0)
	if len(blocks) != 2 || blocks[0].Type != result.BlockParagraph || blocks[1].Type != result.BlockParagraph {
		t.Fatalf("want 2 paragraphs, got %+v", blocks)
	}
	if blocks[1].Order != 1 {
		t.Errorf("second block Order = %d, want 1", blocks[1].Order)
	}
}

func TestParseFencedCode(t *testing.T) {
	md := "```python\nprint('hi')\nx = 1\n```"
	blocks, warns := Parse(md, 0)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	b := find(t, blocks, 0)
	if b.Type != result.BlockCode {
		t.Fatalf("type = %s, want code", b.Type)
	}
	if b.Markdown != md {
		t.Errorf("Markdown not preserved:\n%q", b.Markdown)
	}
	if !strings.Contains(b.Text, "print('hi')") {
		t.Errorf("Text missing code body: %q", b.Text)
	}
}

func TestParseUnclosedFenceWarns(t *testing.T) {
	blocks, warns := Parse("```go\nfoo()", 0)
	if len(warns) == 0 {
		t.Error("unclosed fence should produce a warning")
	}
	if b := find(t, blocks, 0); b.Type != result.BlockCode {
		t.Errorf("type = %s, want code (best effort)", b.Type)
	}
}

func TestParseDisplayFormula(t *testing.T) {
	md := "$$\nE = mc^2\n$$"
	blocks, warns := Parse(md, 0)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	b := find(t, blocks, 0)
	if b.Type != result.BlockFormula {
		t.Fatalf("type = %s, want formula", b.Type)
	}
	if b.Format != "latex" {
		t.Errorf("Format = %q, want latex", b.Format)
	}
	if strings.TrimSpace(b.Latex) != "E = mc^2" {
		t.Errorf("Latex = %q, want %q", b.Latex, "E = mc^2")
	}
	if b.Markdown != md {
		t.Errorf("Markdown not preserved: %q", b.Markdown)
	}
}

func TestParseInlineFormulaStaysInParagraph(t *testing.T) {
	blocks, _ := Parse("The energy formula $E=mc^2$ is famous", 0)
	b := find(t, blocks, 0)
	if b.Type != result.BlockParagraph {
		t.Fatalf("type = %s, want paragraph", b.Type)
	}
	if !strings.Contains(b.Markdown, "$E=mc^2$") {
		t.Errorf("inline formula lost: %q", b.Markdown)
	}
}

func TestParsePipeTable(t *testing.T) {
	md := "| Name | Count |\n| --- | --- |\n| Apple | 3 |\n| Banana | 5 |"
	blocks, warns := Parse(md, 0)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	b := find(t, blocks, 0)
	if b.Type != result.BlockTable {
		t.Fatalf("type = %s, want table", b.Type)
	}
	if b.Format != "pipe" {
		t.Errorf("Format = %q, want pipe", b.Format)
	}
	if b.Markdown != md {
		t.Errorf("Markdown not preserved:\n%q", b.Markdown)
	}
	for _, want := range []string{"Name", "Count", "Apple", "Banana"} {
		if !strings.Contains(b.Text, want) {
			t.Errorf("Text missing %q: %q", want, b.Text)
		}
	}
}

func TestParseMalformedTableDegrades(t *testing.T) {
	md := "| a | b | c |\n| --- |\n| 1 |"
	blocks, warns := Parse(md, 0)
	if len(warns) == 0 {
		t.Error("malformed table should produce a warning")
	}
	if b := find(t, blocks, 0); b.Type != result.BlockParagraph {
		t.Errorf("type = %s, want paragraph (degraded)", b.Type)
	}
}

func TestParseLists(t *testing.T) {
	blocks, _ := Parse("- first item\n- second item\n", 0)
	if len(blocks) != 1 {
		t.Fatalf("want 1 merged list, got %d", len(blocks))
	}
	b := blocks[0]
	if b.Type != result.BlockList || b.Ordered == nil || *b.Ordered {
		t.Errorf("got %+v, want list/ordered=false", b)
	}
	if !strings.Contains(b.Text, "first item") || !strings.Contains(b.Text, "second item") {
		t.Errorf("items missing in Text: %q", b.Text)
	}

	blocks, _ = Parse("1. one\n2. two\n", 0)
	b = find(t, blocks, 0)
	if b.Type != result.BlockList || b.Ordered == nil || !*b.Ordered {
		t.Errorf("got %+v, want list/ordered=true", b)
	}
}

func TestParseQuoteImageHR(t *testing.T) {
	md := "> a quoted line\n\n![img](fig1.png)\n\n---"
	blocks, warns := Parse(md, 0)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	if len(blocks) != 3 {
		t.Fatalf("want 3 blocks, got %d: %+v", len(blocks), blocks)
	}
	if blocks[0].Type != result.BlockQuote {
		t.Errorf("block0 = %s, want quote", blocks[0].Type)
	}
	if blocks[1].Type != result.BlockImage {
		t.Errorf("block1 = %s, want image", blocks[1].Type)
	}
	if blocks[2].Type != result.BlockHR {
		t.Errorf("block2 = %s, want hr", blocks[2].Type)
	}
}

func TestParseEmptyPage(t *testing.T) {
	blocks, warns := Parse("   \n\n  ", 2)
	if len(blocks) != 0 {
		t.Errorf("want 0 blocks, got %d", len(blocks))
	}
	if len(warns) == 0 {
		t.Error("empty page should produce a warning")
	}
}

func TestParseMixedDocumentOrder(t *testing.T) {
	md := `# Report

First paragraph.

| a | b |
| --- | --- |
| 1 | 2 |

$$
x^2
$$

- item one
- item two
`
	blocks, warns := Parse(md, 5)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	want := []string{
		result.BlockHeading, result.BlockParagraph, result.BlockTable,
		result.BlockFormula, result.BlockList,
	}
	if len(blocks) != len(want) {
		t.Fatalf("want %d blocks, got %d: %+v", len(want), len(blocks), blocks)
	}
	for i, w := range want {
		if blocks[i].Type != w {
			t.Errorf("block[%d].Type = %s, want %s", i, blocks[i].Type, w)
		}
		if blocks[i].Order != i {
			t.Errorf("block[%d].Order = %d", i, blocks[i].Order)
		}
		if blocks[i].ID != "p5-b"+string(rune('0'+i)) {
			t.Errorf("block[%d].ID = %s", i, blocks[i].ID)
		}
		if blocks[i].BBox == nil || string(blocks[i].BBox) != "null" {
			t.Errorf("block[%d].BBox = %s, want null", i, blocks[i].BBox)
		}
	}
}
