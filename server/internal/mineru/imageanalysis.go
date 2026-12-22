package mineru

import (
	"html"
	"regexp"
	"strings"
)

// Parsing and deterministic post-processing for image analysis ("Image Analysis:") output,
// ported from the core logic of mineru-vl-utils post_process.image_analysis_postprocess.
// Model output uses <|class_start|>…<|end|> tagged fields.

const (
	imageChartClassStart    = "<|class_start|>"
	imageChartClassEnd      = "<|class_end|>"
	imageChartSubClassStart = "<|sub_class_start|>"
	imageChartSubClassEnd   = "<|sub_class_end|>"
	imageChartCaptionStart  = "<|caption_start|>"
	imageChartCaptionEnd    = "<|caption_end|>"
	imageChartContentStart  = "<|content_start|>"
	imageChartContentEnd    = "<|content_end|>"
)

// ImageChartResult holds normalized fields from image/chart analysis.
type ImageChartResult struct {
	Class    string
	SubClass string
	Caption  string
	Content  string
}

func extractTaggedField(text, startTag, endTag string) string {
	start := strings.Index(text, startTag)
	if start < 0 {
		return ""
	}
	start += len(startTag)
	end := strings.Index(text[start:], endTag)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(text[start : start+end])
}

// ProcessImageOrChart parses image analysis output and applies class-specific cleanup.
func ProcessImageOrChart(content string) ImageChartResult {
	r := ImageChartResult{
		Class:    strings.ToLower(extractTaggedField(content, imageChartClassStart, imageChartClassEnd)),
		SubClass: strings.ToLower(extractTaggedField(content, imageChartSubClassStart, imageChartSubClassEnd)),
		Caption:  extractTaggedField(content, imageChartCaptionStart, imageChartCaptionEnd),
		Content:  extractTaggedField(content, imageChartContentStart, imageChartContentEnd),
	}
	if r.Content == "" &&
		strings.Count(content, imageChartContentStart) == 1 &&
		strings.Count(content, imageChartContentEnd) == 0 {
		if idx := strings.LastIndex(content, imageChartContentStart); idx >= 0 {
			r.Content = strings.TrimSpace(content[idx+len(imageChartContentStart):])
		}
	}

	switch r.Class {
	case "chemical":
		r.Content = ""
	case "flowchart":
		r.Content = normalizeMermaid(r.Content)
	case "chart":
		if r.Content != "" && hasMalformedMarkdownTable(r.Content) {
			r.Content = ""
		}
	}
	return r
}

// --- markdown table validation and conversion ---

var (
	reTableSeparator = regexp.MustCompile(`^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)+\|?\s*$`)
	reMermaidFence   = regexp.MustCompile("(?s)```mermaid\\s*(.*?)\\s*```")
	reAnyFence       = regexp.MustCompile("(?s)```\\s*(.*?)\\s*```")
	reGraphTypos     = regexp.MustCompile(`(?i)^(grap|grapg|graphh)\b`)
	reFlowchartTypos = regexp.MustCompile(`(?i)^(flowchar|flowchartt)\b`)
	reArrowGap1      = regexp.MustCompile(`-\s+->`)
	reArrowGap2      = regexp.MustCompile(`--\s+>`)
	reArrowGap3      = regexp.MustCompile(`-\s+-\s+>`)
	reArrowBare      = regexp.MustCompile(`\s+->\s+`)
	reNode           = regexp.MustCompile(`(?s)([a-zA-Z0-9_\p{Han}\-]+(?:[ \t]+[a-zA-Z0-9_\p{Han}\-]+)*)[ \t]*\[(.*?)\]`)
	reHorizSpace     = regexp.MustCompile(`[ \t]+`)
)

func countMarkdownTableColumns(line string) int {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	return len(strings.Split(s, "|"))
}

func isMarkdownTableRowCandidate(line string) bool {
	s := strings.TrimSpace(line)
	return s != "" && strings.Contains(s, "|") && countMarkdownTableColumns(s) >= 2
}

func splitMarkdownTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")

	var cells []string
	var cur strings.Builder
	escaped := false
	for _, ch := range s {
		if escaped {
			if ch == '|' {
				cur.WriteRune('|')
			} else {
				cur.WriteRune('\\')
				cur.WriteRune(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteRune(ch)
	}
	if escaped {
		cur.WriteRune('\\')
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}

// convertMarkdownTableToHTML converts a valid GFM pipe table to HTML; returns "" if not a valid table.
func convertMarkdownTableToHTML(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	rawLines := strings.Split(strings.TrimSpace(content), "\n")
	lines := make([]string, len(rawLines))
	for i, l := range rawLines {
		lines[i] = strings.TrimSpace(l)
		if lines[i] == "" {
			return ""
		}
	}
	if len(lines) < 2 {
		return ""
	}
	if !isMarkdownTableRowCandidate(lines[0]) || !reTableSeparator.MatchString(lines[1]) {
		return ""
	}
	header := splitMarkdownTableRow(lines[0])
	sep := splitMarkdownTableRow(lines[1])
	if len(header) < 2 || len(sep) != len(header) {
		return ""
	}
	var body [][]string
	for _, line := range lines[2:] {
		if !isMarkdownTableRowCandidate(line) {
			return ""
		}
		row := splitMarkdownTableRow(line)
		if len(row) != len(header) {
			return ""
		}
		body = append(body, row)
	}

	var sb strings.Builder
	sb.WriteString("<table><tr>")
	for _, c := range header {
		sb.WriteString("<th>")
		sb.WriteString(html.EscapeString(c))
		sb.WriteString("</th>")
	}
	sb.WriteString("</tr>")
	for _, row := range body {
		sb.WriteString("<tr>")
		for _, c := range row {
			sb.WriteString("<td>")
			sb.WriteString(html.EscapeString(c))
			sb.WriteString("</td>")
		}
		sb.WriteString("</tr>")
	}
	sb.WriteString("</table>")
	return sb.String()
}

// hasMalformedMarkdownTable detects content that "looks like a table but has invalid structure".
func hasMalformedMarkdownTable(content string) bool {
	lines := strings.Split(content, "\n")
	var sepIdx, rowIdx []int
	for i, line := range lines {
		if reTableSeparator.MatchString(line) {
			sepIdx = append(sepIdx, i)
		}
		if isMarkdownTableRowCandidate(line) {
			rowIdx = append(rowIdx, i)
		}
	}
	foundValid := false
	for _, si := range sepIdx {
		hi := si - 1
		for hi >= 0 && strings.TrimSpace(lines[hi]) == "" {
			hi--
		}
		if hi < 0 || !isMarkdownTableRowCandidate(lines[hi]) {
			return true
		}
		headerCols := countMarkdownTableColumns(lines[hi])
		if headerCols < 2 || countMarkdownTableColumns(lines[si]) != headerCols {
			return true
		}
		for ri := si + 1; ri < len(lines); ri++ {
			if strings.TrimSpace(lines[ri]) == "" || !isMarkdownTableRowCandidate(lines[ri]) {
				break
			}
			if countMarkdownTableColumns(lines[ri]) != headerCols {
				return true
			}
		}
		foundValid = true
	}
	if len(rowIdx) >= 2 && !foundValid {
		return true
	}
	return false
}

// --- degenerate output detection ---

const (
	degenerateMinLines    = 40
	degenerateMinRepeat   = 20
	degenerateRepeatRatio = 0.5
)

// SanitizeImageAnalysisOutput detects free-text degeneration from the image
// analysis VLM (e.g. a decorative photo makes the model repeat "100%" until the
// token budget runs out). Small VLMs are prone to this on unreadable images,
// and the repeated lines would otherwise be indexed as content.
//
// Structured chart/table output is validated by ProcessImageOrChart and is not
// subject to this line heuristic.
func SanitizeImageAnalysisOutput(content string) (string, bool) {
	s := strings.TrimSpace(content)
	if s == "" {
		return content, false
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "<details") || strings.Contains(lower, "<table") || hasMarkdownTable(s) {
		return content, false
	}

	counts := make(map[string]int)
	nonEmpty, maxCount := 0, 0
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		nonEmpty++
		counts[line]++
		if counts[line] > maxCount {
			maxCount = counts[line]
		}
	}
	if nonEmpty >= degenerateMinLines && maxCount >= degenerateMinRepeat &&
		float64(maxCount)/float64(nonEmpty) >= degenerateRepeatRatio {
		return "", true
	}
	return content, false
}

func hasMarkdownTable(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if reTableSeparator.MatchString(line) {
			return true
		}
	}
	return false
}

// --- mermaid normalization (core fixes; deeper fixes like repetition detection not ported) ---

func normalizeMermaid(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	code := strings.TrimSpace(content)
	if m := reMermaidFence.FindStringSubmatch(code); m != nil {
		code = strings.TrimSpace(m[1])
	} else if m := reAnyFence.FindStringSubmatch(code); m != nil {
		code = strings.TrimSpace(m[1])
	}
	if strings.HasPrefix(strings.ToLower(code), "mermaid") {
		code = strings.TrimSpace(code[len("mermaid"):])
	}
	code = reGraphTypos.ReplaceAllString(code, "graph")
	code = reFlowchartTypos.ReplaceAllString(code, "flowchart")

	const bidirToken = "__MERMAID_BIDIR_ARROW__"
	code = strings.ReplaceAll(code, "<-->", bidirToken)
	code = reArrowGap1.ReplaceAllString(code, "-->")
	code = reArrowGap2.ReplaceAllString(code, "-->")
	code = reArrowGap3.ReplaceAllString(code, "-->")
	code = fixBareArrows(code)
	code = strings.ReplaceAll(code, bidirToken, "<-->")
	code = legalizeMermaidNodes(code)
	return "```mermaid\n" + code + "\n```"
}

// fixBareArrows corresponds to (?<![-=])\s+->\s+ → " --> ": arrows preceded by - or =
// (i.e. parts of -- / ->) are left alone.
func fixBareArrows(code string) string {
	locs := reArrowBare.FindAllStringIndex(code, -1)
	if len(locs) == 0 {
		return code
	}
	var sb strings.Builder
	last := 0
	for _, loc := range locs {
		if loc[0] > 0 {
			prev := code[loc[0]-1]
			if prev == '-' || prev == '=' {
				continue
			}
		}
		sb.WriteString(code[last:loc[0]])
		sb.WriteString(" --> ")
		last = loc[1]
	}
	sb.WriteString(code[last:])
	return sb.String()
}

// legalizeMermaidNodes fixes spaces in node IDs and escapes text quotes and newlines.
func legalizeMermaidNodes(code string) string {
	locs := reNode.FindAllStringSubmatchIndex(code, -1)
	if len(locs) == 0 {
		return code
	}
	var sb strings.Builder
	last := 0
	for _, loc := range locs {
		rawID := strings.TrimSpace(code[loc[2]:loc[3]])
		rawText := code[loc[4]:loc[5]]
		if strings.HasPrefix(strings.ToLower(rawID), "subgraph ") ||
			strings.HasPrefix(rawText, `"[`) {
			continue
		}
		nodeID := reHorizSpace.ReplaceAllString(rawID, "_")

		var replacement string
		switch {
		case rawText == "":
			replacement = nodeID + "[]"
		default:
			text := rawText
			if strings.HasPrefix(text, `"`) && strings.HasSuffix(text, `"`) && len(text) >= 2 {
				text = text[1 : len(text)-1]
			}
			text = strings.ReplaceAll(text, `"`, "&quot;")
			text = strings.ReplaceAll(text, "\n", "<br>")
			replacement = nodeID + `["` + text + `"]`
		}
		sb.WriteString(code[last:loc[0]])
		sb.WriteString(replacement)
		last = loc[1]
	}
	sb.WriteString(code[last:])
	return sb.String()
}

// convertPureTableContentToHTML converts pure_table content (HTML / GFM / OTSL) to HTML.
func convertPureTableContentToHTML(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "<table") && strings.HasSuffix(lower, "</table>") {
		return trimmed
	}
	if h := convertMarkdownTableToHTML(content); h != "" {
		return h
	}
	if strings.Contains(content, otslFCEL) || strings.Contains(content, otslNL) {
		return ConvertOTSLToHTML(content)
	}
	return ""
}
