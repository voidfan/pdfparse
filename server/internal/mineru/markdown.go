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

// Markdown 复现 MinerU renderer 的 markdown 组装规则：
//   - 文档标题输出为一级标题，章节/子章节输出为二级标题（对齐参考解析结果）；
//   - image/chart 输出 ![](images/<name>)，识别出的内容（如 <details> 图表数据）
//     紧跟在图片引用之后；没有素材也没有内容时跳过；
//   - 同页连续 ref_text 合并为一个参考文献组（上游 ReferenceGroup），
//     各条之间用三空格硬换行分隔，而不是空行分段；
//   - 非空内容以空行连接；merge_prev 的 text 块并入上一段（CJK 边界不加空格）。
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
			// 上游 render/internals 的 iter_page_units 会把连续 ref_text
			// 归为一个 ReferenceGroup，docvortex 的 markdown 渲染器再以
			// "   \n" 逐条换行（不是空行），这里保持一致。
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
			// 参考文献之后的普通 text 不应再并入引用块之前的段落。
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

// BlockMarkdown 返回单个版面块在 markdown 中的渲染结果。
// 标题块由 MarkdownWithOptions 统一分配层级；直接调用时保持一级标题。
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
	t := strings.TrimSpace(strings.Trim(title, "：:"))
	return strings.Contains(title, "参考文献") ||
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
