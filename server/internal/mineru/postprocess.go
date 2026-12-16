package mineru

import (
	"regexp"
	"strings"
)

const nonTextPlaceholder = "[Non-Text]"

var (
	nonTextKeepTypes = map[string]struct{}{
		TypeHeader: {}, TypeFooter: {},
	}
	nonTextProtectedTypes = map[string]struct{}{
		TypeImage: {}, TypeChart: {}, TypeTable: {}, TypeEquation: {},
		TypeList: {}, TypeImageBlock: {}, TypeEquationBlock: {},
	}
	reTag = regexp.MustCompile(`<[^>]*>`)
)

// PostOptions 对应 mineru-vl-utils MinerUClient 的后处理开关。
type PostOptions struct {
	Simple              bool // simple_post_process：只做表格/图像与占位清理
	HandleEquationBlock bool
	AbandonList         bool
	AbandonParatext     bool
	// EnableTableFormulaEqWrap 打开后把表格内 \(..\)/\[..\] 包成 <eq>…</eq>。
	EnableTableFormulaEqWrap bool
}

// DefaultPostOptions 返回上游默认值（simple_post_process=False,
// handle_equation_block=True）。AbandonParatext 打开以对齐 MinerU renderer
// 的 DEFAULT 展示模式：隐藏页眉/页脚/页码/侧栏/脚注等页面辅助块。
func DefaultPostOptions() PostOptions {
	return PostOptions{HandleEquationBlock: true, AbandonParatext: true}
}

// PostProcess 执行 MinerU 的确定性后处理：OTSL→HTML、图像分析归类、
// list_item→text、[Non-Text] 占位清理、公式修复与 equation_block 合并。
func PostProcess(blocks []Block, opts PostOptions) []Block {
	blocks = simpleProcess(blocks, opts.EnableTableFormulaEqWrap)

	for i := range blocks {
		if blocks[i].Type == TypeListItem {
			blocks[i].Type = TypeText
		}
	}
	blocks = cleanupNonTextPlaceholder(blocks)

	if opts.Simple {
		return blocks
	}

	for i := range blocks {
		b := &blocks[i]
		if b.Content == "" {
			continue
		}
		switch b.Type {
		case TypeEquation:
			b.Content = processEquation(b.Content)
		case TypeText:
			b.Content = processText(b.Content)
		}
	}

	if opts.HandleEquationBlock {
		blocks = handleEquationBlock(blocks)
	}

	for i := range blocks {
		if blocks[i].Type == TypeEquation && blocks[i].Content != "" {
			blocks[i].Content = addEquationBrackets(blocks[i].Content)
		}
	}

	out := make([]Block, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == TypeEquationBlock {
			continue
		}
		if opts.AbandonList && b.Type == TypeList {
			continue
		}
		if _, paratext := paratextTypes[b.Type]; paratext && opts.AbandonParatext {
			continue
		}
		out = append(out, b)
	}
	for i := range out {
		// 代码块里的 \( \) 是源码，不是公式定界符；空白也要保留。
		if out[i].Type == TypeCode || out[i].Type == TypeAlgorithm {
			continue
		}
		switch out[i].Type {
		case TypeTable, TypeEquation, TypeFormulaNumber, TypeList,
			TypeImage, TypeChart, TypeImageBlock, TypeEquationBlock:
			// 表格/公式/列表/图片内容里的空白可能有对齐或缩进语义。
		default:
			// 模型常在行内公式两侧多吐空格（"of  $x$  single"），
			// MinerU 渲染结果是单空格，这里统一压缩。
			out[i].Content = collapseSpaces(out[i].Content)
		}
		out[i].Content = normalizeLatexDelimiters(out[i].Content)
	}
	return out
}

// wrapChartDetails 按 MinerU renderer 的格式把图表分析结果包进折叠块：
//
//	<details>
//	<summary>line</summary>
//
//	| … |
//	</details>
func wrapChartDetails(subType, content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	subType = canonicalChartSubType(subType)
	if subType == "" {
		subType = "chart"
	}
	return "<details>\n<summary>" + subType + "</summary>\n\n" + content + "\n</details>"
}

// canonicalChartSubType 把图像分析模型给出的长标签归一为 MinerU 的短名称：
// "line chart" → "line"、"scatterplot" → "scatter"。未知标签原样保留。
func canonicalChartSubType(subType string) string {
	s := strings.ToLower(strings.TrimSpace(reTag.ReplaceAllString(subType, "")))
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.Join(strings.Fields(s), " ")
	for _, suffix := range []string{" chart", " plot", " graph"} {
		s = strings.TrimSuffix(s, suffix)
	}
	switch s {
	case "scatterplot", "scatter plot":
		return "scatter"
	case "lineplot", "line plot":
		return "line"
	}
	return s
}

// collapseSpaces 把连续空格/制表符压成一个（不跨行，保留换行）。
func collapseSpaces(s string) string {
	if !strings.Contains(s, "  ") && !strings.ContainsRune(s, '\t') {
		return s
	}
	return reSpaces.ReplaceAllString(s, " ")
}

// normalizeLatexDelimiters 把模型原生的 \(..\)/\[..\] 统一为 MinerU 默认的
// $..$ / $$..$$ 定界符（与旧版服务输出一致）。
func normalizeLatexDelimiters(s string) string {
	if !strings.Contains(s, `\(`) && !strings.Contains(s, `\[`) {
		return s
	}
	s = reDisplayMath.ReplaceAllStringFunc(s, func(m string) string {
		return "$$" + m[2:len(m)-2] + "$$"
	})
	s = reInlineMath.ReplaceAllStringFunc(s, func(m string) string {
		return "$" + strings.TrimSpace(m[2:len(m)-2]) + "$"
	})
	return s
}

func simpleProcess(blocks []Block, wrapTableEq bool) []Block {
	for i := range blocks {
		b := &blocks[i]
		if b.Type == TypeTable && b.Content != "" {
			if h := ConvertOTSLToHTML(b.Content); h != "" {
				b.Content = h
			}
			if wrapTableEq {
				b.Content = wrapTableFormulaDelimiters(b.Content)
			}
		}
		if (b.Type == TypeImage || b.Type == TypeChart) && b.Content != "" {
			r := ProcessImageOrChart(b.Content)
			switch r.Class {
			case "pure_table":
				b.Type = TypeTable
				b.Content = convertPureTableContentToHTML(r.Content)
				if b.Content != "" && wrapTableEq {
					b.Content = wrapTableFormulaDelimiters(b.Content)
				}
			case "pure_formula":
				b.Type = TypeEquation
				b.Content = r.Content
			case "chart":
				b.Type = TypeChart
				b.SubType = r.SubClass
				b.Content = wrapChartDetails(r.SubClass, r.Content)
			default:
				b.Type = TypeImage
				b.SubType = r.Class
				if r.Class == "natural_image" || r.Content == "" {
					b.Content = r.Caption
				} else {
					b.Content = r.Content
				}
			}
		}
	}
	return blocks
}

// wrapTableFormulaDelimiters 把表格内容中 \(..\)/\[..\] 包成 <eq>…</eq>，
// 已在 <eq>…</eq> 内的片段跳过。
func wrapTableFormulaDelimiters(content string) string {
	locs := reEqTag.FindAllStringIndex(content, -1)
	var sb strings.Builder
	last := 0
	wrap := func(part string) string {
		part = reInlineTex.ReplaceAllStringFunc(part, func(m string) string {
			return "<eq>" + strings.TrimSpace(m[2:len(m)-2]) + "</eq>"
		})
		part = reBlockTex.ReplaceAllStringFunc(part, func(m string) string {
			return "<eq>" + strings.TrimSpace(m[2:len(m)-2]) + "</eq>"
		})
		return part
	}
	for _, loc := range locs {
		sb.WriteString(wrap(content[last:loc[0]]))
		sb.WriteString(content[loc[0]:loc[1]])
		last = loc[1]
	}
	sb.WriteString(wrap(content[last:]))
	return sb.String()
}

var (
	reEqTag     = regexp.MustCompile(`(?s)<eq>.*?</eq>`)
	reInlineTex = regexp.MustCompile(`(?s)\\\((.+?)\\\)`)
	reBlockTex  = regexp.MustCompile(`(?s)\\\[(.+?)\\\]`)
)

func cleanupNonTextPlaceholder(blocks []Block) []Block {
	out := make([]Block, 0, len(blocks))
	for _, b := range blocks {
		if strings.TrimSpace(b.Content) != nonTextPlaceholder {
			out = append(out, b)
			continue
		}
		if _, keep := nonTextKeepTypes[b.Type]; keep {
			b.Content = ""
			out = append(out, b)
			continue
		}
		if _, protect := nonTextProtectedTypes[b.Type]; protect {
			out = append(out, b)
		}
	}
	return out
}

// handleEquationBlock 把覆盖多个 equation 的 equation_block 合并为一个公式
// （多个 \tag 会降级为括号编号）。
func handleEquationBlock(blocks []Block) []Block {
	var eqBlockIdx, eqIdx []int
	for i, b := range blocks {
		switch b.Type {
		case TypeEquationBlock:
			eqBlockIdx = append(eqBlockIdx, i)
		case TypeEquation:
			eqIdx = append(eqIdx, i)
		}
	}

	spans := make(map[int][]int)
	for _, bi := range eqBlockIdx {
		var covered []int
		for _, ei := range eqIdx {
			// 与上游 equation_block._bbox_cover_ratio 一致：
			// 交集 / 公式框面积（equation_block 覆盖了多少公式）。
			if bboxCoverRatio(blocks[ei].BBox, blocks[bi].BBox) > 0.9 {
				covered = append(covered, ei)
			}
		}
		if len(covered) > 1 {
			spans[bi] = covered
		}
	}
	if len(spans) == 0 {
		return blocks
	}

	inSpan := make(map[int]struct{})
	for _, idxs := range spans {
		for _, i := range idxs {
			inSpan[i] = struct{}{}
		}
	}

	out := make([]Block, 0, len(blocks))
	for i, b := range blocks {
		if _, drop := inSpan[i]; drop {
			continue
		}
		if idxs, ok := spans[i]; ok {
			contents := make([]string, 0, len(idxs))
			for _, ei := range idxs {
				contents = append(contents, blocks[ei].Content)
			}
			out = append(out, Block{
				Type: TypeEquation, BBox: b.BBox, Angle: b.Angle,
				AngleSet: b.AngleSet, Content: combineEquations(contents),
			})
			continue
		}
		if b.Type == TypeEquationBlock {
			continue
		}
		out = append(out, b)
	}
	return out
}

var reTagCommand = regexp.MustCompile(`\\tag\s*\{([^}]*)\}`)

func combineEquations(contents []string) string {
	totalTags := 0
	for _, c := range contents {
		totalTags += len(reTagCommand.FindAllString(c, -1))
	}
	if totalTags > 1 {
		for i, c := range contents {
			contents[i] = reTagCommand.ReplaceAllString(c, `($1)`)
		}
	}
	var sb strings.Builder
	sb.WriteString(`\begin{array}{l} `)
	for _, c := range contents {
		sb.WriteString(c)
		sb.WriteString(` \\ `)
	}
	sb.WriteString(`\end{array}`)
	return sb.String()
}

// addEquationBrackets 为公式补上块级 \[ … \] 定界符。
func addEquationBrackets(content string) string {
	s := strings.TrimSpace(content)
	if !strings.HasPrefix(s, `\[`) {
		s = "\\[\n" + s
	}
	if !strings.HasSuffix(s, `\]`) {
		s = s + "\n\\]"
	}
	return s
}
