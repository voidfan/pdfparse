// Package mdparse 将页 markdown 确定性解析为结构化 Block 列表。
//
// 1.2B VLM 直出坐标 JSON 不稳定，结构化结果由本包从 markdown 解析生成；
// bbox 字段预留（单阶段恒 null），两阶段管线可回填真实坐标。
package mdparse

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"mineru/server/internal/result"
)

// Parse 把单页 markdown 解析为 blocks（含页内阅读序）与页级 warnings。
func Parse(markdown string, pageIndex int) ([]result.Block, []string) {
	p := &parser{
		lines:     splitLines(markdown),
		pageIndex: pageIndex,
	}
	blocks := p.run()
	if len(blocks) == 0 && strings.TrimSpace(markdown) == "" {
		p.warn("empty page")
	}
	for i := range blocks {
		blocks[i].Order = i
		blocks[i].ID = fmt.Sprintf("p%d-b%d", pageIndex, i)
		blocks[i].BBox = json.RawMessage("null")
	}
	return blocks, p.warnings
}

type parser struct {
	lines     []string
	pageIndex int
	warnings  []string
}

func (p *parser) warn(format string, a ...any) {
	p.warnings = append(p.warnings, fmt.Sprintf(format, a...))
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func (p *parser) emit(blocks *[]result.Block, typ, markdown, text string) {
	*blocks = append(*blocks, result.Block{
		Type:     typ,
		Markdown: markdown,
		Text:     text,
		Order:    len(*blocks),
	})
}

var (
	reATXHeading = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	reHR         = regexp.MustCompile(`^(\s{0,3})(-{3,}|\*{3,}|_{3,})\s*$`)
	reFence      = regexp.MustCompile(`^\s{0,3}(` + "```" + `|~~~)`)
	reQuote      = regexp.MustCompile(`^>\s?`)
	reImageOnly  = regexp.MustCompile(`^!\[([^\]]*)\]\([^)]*\)\s*$`)
	reULItem     = regexp.MustCompile(`^(\s*)([-*+])\s+(.*)$`)
	reOLItem     = regexp.MustCompile(`^(\s*)(\d{1,9}[.)])\s+(.*)$`)
	reSetextUL   = regexp.MustCompile(`^\s{0,3}=+\s*$`)
	reSetextLL   = regexp.MustCompile(`^\s{0,3}-+\s*$`)
)

func (p *parser) run() []result.Block {
	var blocks []result.Block
	i := 0
	n := len(p.lines)

	isBlank := func(j int) bool { return j < n && strings.TrimSpace(p.lines[j]) == "" }

	for i < n {
		if isBlank(i) {
			i++
			continue
		}
		line := p.lines[i]
		trimmed := strings.TrimSpace(line)

		switch {
		case reFence.MatchString(line):
			var b result.Block
			b, i = p.parseFencedCode(i)
			blocks = append(blocks, b)

		case strings.HasPrefix(trimmed, "$$"):
			var b result.Block
			b, i = p.parseFormula(i)
			blocks = append(blocks, b)

		case reATXHeading.MatchString(line):
			m := reATXHeading.FindStringSubmatch(line)
			p.emit(&blocks, result.BlockHeading, line, stripInline(m[2]))
			blocks[len(blocks)-1].Level = len(m[1])
			i++

		case p.tableStartsAt(i):
			var b result.Block
			b, i = p.parseTable(i)
			blocks = append(blocks, b)

		case reHR.MatchString(line):
			p.emit(&blocks, result.BlockHR, line, "")
			i++

		case reQuote.MatchString(line):
			var b result.Block
			b, i = p.parseQuote(i)
			blocks = append(blocks, b)

		case reImageOnly.MatchString(trimmed):
			alt := reImageOnly.FindStringSubmatch(trimmed)[1]
			p.emit(&blocks, result.BlockImage, line, alt)
			i++

		case reULItem.MatchString(line) || reOLItem.MatchString(line):
			var b result.Block
			b, i = p.parseList(i)
			blocks = append(blocks, b)

		default:
			var b result.Block
			b, i = p.parseParagraph(i)
			blocks = append(blocks, b)
		}
	}
	return blocks
}

// parseFencedCode 解析 ``` / ~~~ 围栏代码块；未闭合产生 warning（尽力输出）。
func (p *parser) parseFencedCode(start int) (result.Block, int) {
	fence := reFence.FindStringSubmatch(p.lines[start])[1]
	i := start + 1
	closed := false
	for i < len(p.lines) {
		if strings.HasPrefix(strings.TrimSpace(p.lines[i]), fence) {
			closed = true
			i++
			break
		}
		i++
	}
	if !closed {
		p.warn("unclosed code fence at line %d", start+1)
	}
	raw := strings.Join(p.lines[start:i], "\n")
	body := strings.Join(p.lines[start+1:i-boolInt(closed)], "\n")
	return result.Block{Type: result.BlockCode, Markdown: raw, Text: body, Order: -1}, i
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// parseFormula 解析独立 $$…$$ 公式块。
func (p *parser) parseFormula(start int) (result.Block, int) {
	first := strings.TrimSpace(p.lines[start])
	i := start
	var latex string
	if len(first) > 2 && strings.HasSuffix(first, "$$") {
		// 单行 $$...$$
		latex = strings.TrimSpace(first[2 : len(first)-2])
		i = start + 1
	} else {
		i = start + 1
		var body []string
		closed := false
		for i < len(p.lines) {
			if strings.Contains(p.lines[i], "$$") {
				closed = true
				i++
				break
			}
			body = append(body, p.lines[i])
			i++
		}
		if !closed {
			p.warn("unclosed formula block at line %d", start+1)
		}
		latex = strings.TrimSpace(strings.Join(body, "\n"))
	}
	raw := strings.Join(p.lines[start:i], "\n")
	return result.Block{Type: result.BlockFormula, Markdown: raw, Text: latex,
		Format: "latex", Latex: latex, Order: -1}, i
}

// tableStartsAt 判断 i 处是否为 GFM 管道表开头（当前行含 |，下一行是分隔行）。
func (p *parser) tableStartsAt(i int) bool {
	if i+1 >= len(p.lines) {
		return false
	}
	if !strings.Contains(p.lines[i], "|") {
		return false
	}
	return isDelimiterRow(p.lines[i+1])
}

func isDelimiterRow(line string) bool {
	t := strings.TrimSpace(line)
	if !strings.Contains(t, "|") || !strings.Contains(t, "-") {
		return false
	}
	cells := splitTableCells(t)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		c = strings.TrimSpace(c)
		if c == "" {
			return false
		}
		for _, r := range c {
			if r != '-' && r != ':' && r != ' ' {
				return false
			}
		}
		if !strings.Contains(c, "-") {
			return false
		}
	}
	return true
}

func splitTableCells(row string) []string {
	t := strings.TrimSpace(row)
	t = strings.TrimPrefix(t, "|")
	t = strings.TrimSuffix(t, "|")
	parts := strings.Split(t, "|")
	cells := make([]string, 0, len(parts))
	for _, c := range parts {
		cells = append(cells, strings.TrimSpace(c))
	}
	return cells
}

// parseTable 解析管道表；列数不一致时降级为 paragraph 并给出 warning。
func (p *parser) parseTable(start int) (result.Block, int) {
	i := start
	var rows []string
	for i < len(p.lines) {
		t := strings.TrimSpace(p.lines[i])
		if t == "" || !strings.Contains(t, "|") {
			break
		}
		rows = append(rows, p.lines[i])
		i++
	}
	raw := strings.Join(rows, "\n")

	cols := len(splitTableCells(rows[0]))
	wellFormed := len(rows) >= 2 && isDelimiterRow(rows[1]) &&
		len(splitTableCells(rows[1])) == cols
	if wellFormed {
		for _, r := range rows[2:] {
			if len(splitTableCells(r)) != cols {
				wellFormed = false
				break
			}
		}
	}
	if !wellFormed {
		p.warn("malformed table at line %d (inconsistent column counts), degraded to paragraph", start+1)
		text := stripInline(strings.Join(rows, "\n"))
		return result.Block{Type: result.BlockParagraph, Markdown: raw, Text: text, Order: -1}, i
	}

	var textRows []string
	for ri, r := range rows {
		if ri == 1 { // 分隔行
			continue
		}
		textRows = append(textRows, strings.Join(splitTableCells(r), " | "))
	}
	return result.Block{Type: result.BlockTable, Markdown: raw,
		Text: strings.Join(textRows, "\n"), Format: "pipe", Order: -1}, i
}

func (p *parser) parseQuote(start int) (result.Block, int) {
	i := start
	var content []string
	var raw []string
	for i < len(p.lines) {
		if !reQuote.MatchString(p.lines[i]) {
			break
		}
		raw = append(raw, p.lines[i])
		content = append(content, reQuote.ReplaceAllString(p.lines[i], ""))
		i++
	}
	return result.Block{Type: result.BlockQuote, Markdown: strings.Join(raw, "\n"),
		Text: joinSoftWrap(content), Order: -1}, i
}

func (p *parser) parseList(start int) (result.Block, int) {
	ordered := reOLItem.MatchString(p.lines[start])
	i := start
	var raw []string
	var items []string
	for i < len(p.lines) {
		line := p.lines[i]
		if strings.TrimSpace(line) == "" {
			break
		}
		if m := reOLItem.FindStringSubmatch(line); m != nil {
			raw = append(raw, line)
			items = append(items, m[3])
			i++
			continue
		}
		if m := reULItem.FindStringSubmatch(line); m != nil {
			raw = append(raw, line)
			items = append(items, m[3])
			i++
			continue
		}
		// 缩进续行归属上一项
		if len(items) > 0 && (strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t")) {
			raw = append(raw, line)
			items[len(items)-1] += " " + strings.TrimSpace(line)
			i++
			continue
		}
		break
	}
	return result.Block{Type: result.BlockList, Markdown: strings.Join(raw, "\n"),
		Text: stripInline(joinSoftWrap(items)), Ordered: &ordered, Order: -1}, i
}

// parseParagraph 累积连续普通文本行；后随 ===/--- 行时按 setext 标题处理。
func (p *parser) parseParagraph(start int) (result.Block, int) {
	i := start
	var raw []string
	for i < len(p.lines) {
		line := p.lines[i]
		t := strings.TrimSpace(line)
		if t == "" {
			break
		}
		// 下一行开启新结构则停止
		if len(raw) > 0 && (reFence.MatchString(line) || strings.HasPrefix(t, "$$") ||
			reATXHeading.MatchString(line) || reHR.MatchString(line) && !reSetextLL.MatchString(line) ||
			reQuote.MatchString(line) || reImageOnly.MatchString(t) ||
			reULItem.MatchString(line) || reOLItem.MatchString(line) ||
			p.tableStartsAt(i)) {
			break
		}
		// setext 标题下划线
		if len(raw) > 0 && (reSetextUL.MatchString(line) || reSetextLL.MatchString(line)) {
			level := 2
			if reSetextUL.MatchString(line) {
				level = 1
			}
			headRaw := append(append([]string{}, p.lines[start:i]...), line)
			text := stripInline(joinSoftWrap(raw))
			return result.Block{Type: result.BlockHeading, Level: level,
				Markdown: strings.Join(headRaw, "\n"), Text: text, Order: -1}, i + 1
		}
		raw = append(raw, line)
		i++
	}
	return result.Block{Type: result.BlockParagraph, Markdown: strings.Join(raw, "\n"),
		Text: stripInline(joinSoftWrap(raw)), Order: -1}, i
}

// joinSoftWrap 拼接软换行：CJK 边界不加空格，其余加单空格。
func joinSoftWrap(lines []string) string {
	var sb strings.Builder
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if sb.Len() > 0 {
			prev := []rune(sb.String())
			next := []rune(ln)
			if !isCJK(prev[len(prev)-1]) && !isCJK(next[0]) {
				sb.WriteByte(' ')
			}
		}
		sb.WriteString(ln)
	}
	return sb.String()
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		(r >= 0x3000 && r <= 0x303F) || // CJK 标点
		(r >= 0xFF00 && r <= 0xFFEF) // 全角字符
}

var (
	reImgLink  = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	reLink     = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reCodeSpan = regexp.MustCompile("`([^`]*)`")
	reEmphasis = regexp.MustCompile(`(\*\*\*|\*\*|\*|___|__|_|~~)`)
	reBoldHTML = regexp.MustCompile(`</?(b|strong|i|em)>`)
)

// stripInline 去除行内 markdown 标记，得到纯文本。
func stripInline(s string) string {
	s = reImgLink.ReplaceAllString(s, "$1")
	s = reLink.ReplaceAllString(s, "$1")
	s = reCodeSpan.ReplaceAllString(s, "$1")
	s = reBoldHTML.ReplaceAllString(s, "")
	s = reEmphasis.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}
