package mineru

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MarkdownOptions controls markdown assembly.
type MarkdownOptions struct {
	// IncludeChartDetails keeps the <details> payload produced by image/chart
	// analysis in the markdown. When false it is omitted from the markdown;
	// the same data stays in structured_content/middle_json.
	IncludeChartDetails bool
	// PageIndex is the 0-based page being rendered. Markdown is assembled per
	// page, so the document-title rule (first heading of page 0) needs it.
	PageIndex int
}

// Markdown reproduces the MinerU renderer's markdown assembly rules:
//   - document titles render as level-one headings; sections/subsections as level-two headings (matching the reference parse output);
//   - image/chart render as ![](images/<name>), with recognized content (e.g. <details> chart data)
//     immediately after the image reference; skipped when there is neither asset nor content;
//   - consecutive ref_text on the same page merge into one reference group (upstream ReferenceGroup),
//     entries separated by a three-space hard line break rather than a blank-line paragraph;
//   - non-empty content is joined by blank lines; merge_prev text blocks join the previous paragraph (no space added at a CJK boundary).
func Markdown(blocks []Block) string {
	return MarkdownWithOptions(blocks, MarkdownOptions{IncludeChartDetails: true})
}

// MarkdownWithOptions is Markdown with explicit render options.
func MarkdownWithOptions(blocks []Block, opts MarkdownOptions) string {
	parts := make([]string, 0, len(blocks))
	lastTextIdx := -1
	headingSeen := false
	refsSeen := false
	for i := 0; i < len(blocks); i++ {
		b := blocks[i]
		if b.Type == TypeRefText {
			// upstream render/internals' iter_page_units groups consecutive ref_text
			// into one ReferenceGroup, and docvortex's markdown renderer breaks
			// each entry with "   \n" (not a blank line); we keep that behavior.
			var items []string
			for ; i < len(blocks) && blocks[i].Type == TypeRefText; i++ {
				if content := strings.TrimRight(BlockMarkdown(blocks[i]), " \t"); content != "" {
					items = append(items, content)
				}
			}
			i--
			if len(items) > 0 {
				parts = append(parts, strings.Join(items, "   \n"))
			}
			// Plain text after references must not merge into the paragraph before the reference block.
			lastTextIdx = -1
			continue
		}

		var content string
		if isHeadingType(b.Type) {
			title := headingText(b.Content)
			if title == "" {
				continue
			}
			level := headingLevel(title, b.Type, !headingSeen && opts.PageIndex == 0, refsSeen)
			content = strings.Repeat("#", level) + " " + title
			headingSeen = true
			if isReferenceHeading(title) {
				refsSeen = true
			}
		} else {
			content = BlockMarkdown(b)
			if (b.Type == TypeImage || b.Type == TypeChart) && !opts.IncludeChartDetails {
				content = stripChartDetails(content)
			}
		}
		if content == "" {
			continue
		}
		if b.MergePrev && lastTextIdx >= 0 && lastTextIdx < len(parts) {
			if !containsCJK(content) {
				content = " " + content
			}
			parts[lastTextIdx] += content
			continue
		}
		parts = append(parts, content)
		if b.Type == TypeText {
			lastTextIdx = len(parts) - 1
		}
	}
	return strings.Join(parts, "\n\n")
}

// BlockMarkdown returns the markdown rendering of a single layout block.
// Heading levels are assigned by MarkdownWithOptions; direct calls keep level one.
func BlockMarkdown(b Block) string {
	switch b.Type {
	case TypeDocTitle, TypeTitle, TypeParagraphTitle:
		title := headingText(b.Content)
		if title == "" {
			return ""
		}
		return "# " + title
	case TypeImage, TypeChart:
		ref := ""
		if b.ImageName != "" {
			ref = "![](images/" + b.ImageName + ")"
		}
		content := strings.TrimSpace(b.Content)
		switch {
		case ref != "" && content != "":
			return ref + "\n\n" + content
		case ref != "":
			return ref
		default:
			return content
		}
	}
	return b.Content
}

func isHeadingType(t string) bool {
	return t == TypeDocTitle || t == TypeTitle || t == TypeParagraphTitle
}

func headingText(content string) string {
	return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(content), "#"))
}

// headingLevel infers the markdown level the way the reference parser renders
// this family of documents: document titles and a trailing original-language
// title are `#`; sections and subsections are `##`.
func headingLevel(title, typ string, firstOnFirstPage, refsSeen bool) int {
	if typ == TypeDocTitle || firstOnFirstPage {
		return 1
	}
	// The original English title at the end of a Chinese paper is a document
	// title, not a section. It has no CJK and either follows the references or
	// is long enough to be a title rather than a section label.
	if !containsCJK(title) && (refsSeen || utf8.RuneCountInString(title) >= 40) {
		return 1
	}
	return 2
}

func isReferenceHeading(title string) bool {
	t := strings.TrimSpace(strings.Trim(title, "\uff1a:"))
	return strings.Contains(title, "\u53c2\u8003\u6587\u732e") ||
		strings.EqualFold(t, "references") ||
		strings.EqualFold(t, "reference")
}

var (
	reChartDetails = regexp.MustCompile(`(?is)<details\b[^>]*>.*?</details>`)
	reBlankLines   = regexp.MustCompile(`\n{3,}`)
)

func stripChartDetails(s string) string {
	s = reChartDetails.ReplaceAllString(s, "")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) ||
			unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) ||
			(r >= 0x3400 && r <= 0x4DBF) {
			return true
		}
	}
	return false
}
