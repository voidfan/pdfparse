package mineru

import (
	"html"
	"strconv"
	"strings"
)

// OTSL (Open Table Structure Language) markers.
const (
	otslNL   = "<nl>"
	otslFCEL = "<fcel>"
	otslECEL = "<ecel>"
	otslLCEL = "<lcel>"
	otslUCEL = "<ucel>"
	otslXCEL = "<xcel>"
)

var otslTokens = map[string]struct{}{
	otslNL: {}, otslFCEL: {}, otslECEL: {}, otslLCEL: {}, otslUCEL: {}, otslXCEL: {},
}

type otslCell struct {
	text     string
	rowSpan  int
	colSpan  int
	startRow int
	endRow   int
	startCol int
	endCol   int
}

// ConvertOTSLToHTML converts OTSL table content to HTML (ported from
// mineru-vl-utils post_process.otsl2html.convert_otsl_to_html).
// Content already wrapped in <table>…</table> is returned as-is.
func ConvertOTSLToHTML(content string) string {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(strings.ToLower(trimmed), "<table") &&
		strings.HasSuffix(strings.ToLower(trimmed), "</table>") {
		return trimmed
	}

	tokens, texts := otslExtractTokensAndText(content)
	if len(tokens) == 0 {
		return ""
	}
	cells, rows := otslParseTexts(texts, tokens)
	if len(cells) == 0 || len(rows) == 0 {
		return ""
	}
	return otslExportHTML(cells, len(rows), maxRowLen(rows))
}

// otslExtractTokensAndText returns both the token sequence and the "text/token interleaved" sequence.
// Python uses re.split capture groups to keep tokens; here we rebuild from match positions.
func otslExtractTokensAndText(s string) (tokens, texts []string) {
	var locs [][]int
	last := 0
	for _, tok := range []string{otslNL, otslFCEL, otslECEL, otslLCEL, otslUCEL, otslXCEL} {
		start := 0
		for {
			idx := strings.Index(s[start:], tok)
			if idx < 0 {
				break
			}
			pos := start + idx
			locs = append(locs, []int{pos, pos + len(tok)})
			start = pos + len(tok)
		}
	}
	// Sort by position (tokens do not overlap).
	for i := 1; i < len(locs); i++ {
		for j := i; j > 0 && locs[j][0] < locs[j-1][0]; j-- {
			locs[j], locs[j-1] = locs[j-1], locs[j]
		}
	}

	for _, loc := range locs {
		if loc[0] > last {
			if p := s[last:loc[0]]; strings.TrimSpace(p) != "" {
				texts = append(texts, p)
			}
		}
		tok := s[loc[0]:loc[1]]
		tokens = append(tokens, tok)
		texts = append(texts, tok)
		last = loc[1]
	}
	if last < len(s) {
		if p := s[last:]; strings.TrimSpace(p) != "" {
			texts = append(texts, p)
		}
	}
	return tokens, texts
}

func otslParseTexts(texts, tokens []string) ([]otslCell, [][]string) {
	// Split tokens into rows on <nl>; empty groups from consecutive <nl> are dropped.
	var rows [][]string
	var cur []string
	for _, tok := range tokens {
		if tok == otslNL {
			if len(cur) > 0 {
				rows = append(rows, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, tok)
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	if len(rows) == 0 {
		return nil, nil
	}

	// Pad the matrix and rebuild texts from the padded token sequence.
	maxCols := maxRowLen(rows)
	for i := range rows {
		for len(rows[i]) < maxCols {
			rows[i] = append(rows[i], otslECEL)
		}
	}
	rebuilt := make([]string, 0, len(texts)+len(rows)*maxCols)
	textIdx := 0
	for _, row := range rows {
		for _, tok := range row {
			rebuilt = append(rebuilt, tok)
			if textIdx < len(texts) && texts[textIdx] == tok {
				textIdx++
				if textIdx < len(texts) && !isOTSLToken(texts[textIdx]) {
					rebuilt = append(rebuilt, texts[textIdx])
					textIdx++
				}
			}
		}
		rebuilt = append(rebuilt, otslNL)
		if textIdx < len(texts) && texts[textIdx] == otslNL {
			textIdx++
		}
	}
	texts = rebuilt

	var cells []otslCell
	rIdx, cIdx := 0, 0
	for i, tok := range texts {
		if tok == otslFCEL || tok == otslECEL {
			rowSpan, colSpan, rightOffset := 1, 1, 1
			cellText := ""
			if tok != otslECEL && i+1 < len(texts) && !isOTSLToken(texts[i+1]) {
				cellText = texts[i+1]
				rightOffset = 2
			}

			nextRight := ""
			if i+rightOffset < len(texts) {
				nextRight = texts[i+rightOffset]
			}
			nextBottom := ""
			if rIdx+1 < len(rows) && cIdx < len(rows[rIdx+1]) {
				nextBottom = rows[rIdx+1][cIdx]
			}
			if nextRight == otslLCEL || nextRight == otslXCEL {
				colSpan += countRight(rows, cIdx+1, rIdx, otslLCEL, otslXCEL)
			}
			if nextBottom == otslUCEL || nextBottom == otslXCEL {
				rowSpan += countDown(rows, cIdx, rIdx+1, otslUCEL, otslXCEL)
			}

			cells = append(cells, otslCell{
				text:     strings.TrimSpace(cellText),
				rowSpan:  rowSpan,
				colSpan:  colSpan,
				startRow: rIdx, endRow: rIdx + rowSpan,
				startCol: cIdx, endCol: cIdx + colSpan,
			})
		}
		if isOTSLToken(tok) {
			cIdx++
		}
		if tok == otslNL {
			rIdx++
			cIdx = 0
		}
	}
	return cells, rows
}

func isOTSLToken(tok string) bool {
	_, ok := otslTokens[tok]
	return ok
}

func countRight(rows [][]string, cIdx, rIdx int, tokens ...string) int {
	span := 0
	for c := cIdx; c < len(rows[rIdx]); c++ {
		if !containsToken(tokens, rows[rIdx][c]) {
			return span
		}
		span++
	}
	return span
}

func countDown(rows [][]string, cIdx, rIdx int, tokens ...string) int {
	span := 0
	for r := rIdx; r < len(rows); r++ {
		if cIdx >= len(rows[r]) || !containsToken(tokens, rows[r][cIdx]) {
			return span
		}
		span++
	}
	return span
}

func containsToken(tokens []string, tok string) bool {
	for _, t := range tokens {
		if t == tok {
			return true
		}
	}
	return false
}

func maxRowLen(rows [][]string) int {
	n := 0
	for _, r := range rows {
		if len(r) > n {
			n = len(r)
		}
	}
	return n
}

func otslExportHTML(cells []otslCell, nrows, ncols int) string {
	if len(cells) == 0 || nrows <= 0 || ncols <= 0 {
		return ""
	}
	// The grid records the cell owning each position (row/col spans cover their range).
	grid := make([][]*otslCell, nrows)
	for i := range grid {
		grid[i] = make([]*otslCell, ncols)
	}
	for ci := range cells {
		c := &cells[ci]
		for i := c.startRow; i < c.endRow && i < nrows; i++ {
			for j := c.startCol; j < c.endCol && j < ncols; j++ {
				grid[i][j] = c
			}
		}
	}

	var sb strings.Builder
	sb.WriteString("<table>")
	for i := 0; i < nrows; i++ {
		sb.WriteString("<tr>")
		for j := 0; j < ncols; j++ {
			c := grid[i][j]
			if c == nil || c.startRow != i || c.startCol != j {
				continue
			}
			sb.WriteString("<td")
			if c.rowSpan > 1 {
				sb.WriteString(` rowspan="`)
				sb.WriteString(strconv.Itoa(c.rowSpan))
				sb.WriteString(`"`)
			}
			if c.colSpan > 1 {
				sb.WriteString(` colspan="`)
				sb.WriteString(strconv.Itoa(c.colSpan))
				sb.WriteString(`"`)
			}
			sb.WriteString(">")
			sb.WriteString(html.EscapeString(strings.TrimSpace(c.text)))
			sb.WriteString("</td>")
		}
		sb.WriteString("</tr>")
	}
	sb.WriteString("</table>")
	return sb.String()
}
