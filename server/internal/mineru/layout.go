package mineru

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// layoutBoxRe 对应 mineru-vl-utils 的 _layout_re：
// <|box_start|>x1 y1 x2 y2<|box_end|><|ref_start|>type<|ref_end|>
// 后续可选的旋转记号与尾部说明由调用方按匹配区间切出。
var layoutBoxRe = regexp.MustCompile(
	`<\|box_start\|>\s*(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s*<\|box_end\|>` +
		`\s*<\|ref_start\|>(\w+?)\s*<\|ref_end\|>`)

var angleTokens = []struct {
	token string
	angle int
}{
	{"<|rotate_up|>", 0},
	{"<|rotate_right|>", 90},
	{"<|rotate_down|>", 180},
	{"<|rotate_left|>", 270},
}

// ParseLayout 解析布局检测的记号流为版面块，并执行 MinerU 的两步清理：
// 同类型同角度 IoU 去重、剔除被表格完全覆盖的 text/equation 块。
func ParseLayout(output string, opts Options) ([]Block, []string) {
	opts = opts.withDefaults()
	locs := layoutBoxRe.FindAllStringSubmatchIndex(output, -1)
	if len(locs) == 0 {
		if strings.TrimSpace(output) != "" {
			return nil, []string{"layout output does not match expected format"}
		}
		return nil, nil
	}

	var warnings []string
	blocks := make([]Block, 0, len(locs))
	for i, loc := range locs {
		x1, ok1 := atoiGroup(output, loc, 1)
		y1, ok2 := atoiGroup(output, loc, 2)
		x2, ok3 := atoiGroup(output, loc, 3)
		y2, ok4 := atoiGroup(output, loc, 4)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			warnings = append(warnings, "layout output has unparsable bbox")
			continue
		}
		bbox, ok := convertBBox(x1, y1, x2, y2)
		if !ok {
			warnings = append(warnings, fmt.Sprintf(
				"layout output has invalid bbox %d %d %d %d", x1, y1, x2, y2))
			continue
		}

		typ := strings.ToLower(output[loc[10]:loc[11]])
		if typ == "unknown" {
			typ = TypeImage
		}
		if typ == "inline_formula" {
			// 行内公式不单独成块（与上游一致）。
			continue
		}
		if !ValidType(typ) {
			warnings = append(warnings, fmt.Sprintf("layout output has unknown block type %q", typ))
			continue
		}

		// 尾部 = 本块 ref_end 之后、下一个 box_start 之前的内容，
		// 其中包含可选的旋转记号与 merge_prev 标识。
		tailEnd := len(output)
		if i+1 < len(locs) {
			tailEnd = locs[i+1][0]
		}
		tail := output[loc[1]:tailEnd]

		angle, angleSet := parseAngle(tail)
		b := Block{Type: typ, BBox: bbox, Angle: angle, AngleSet: angleSet}
		if typ == TypeText {
			b.MergePrev = strings.Contains(tail, "txt_contd_tgt")
		}
		blocks = append(blocks, b)
	}

	blocks = deduplicate(blocks, opts.DedupIoU)
	blocks = filterTableInternal(blocks, opts.InternalBlockThreshold)
	return blocks, warnings
}

func atoiGroup(s string, loc []int, group int) (int, bool) {
	if 2*group+1 >= len(loc) || loc[2*group] < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[loc[2*group]:loc[2*group+1]])
	if err != nil {
		return 0, false
	}
	return n, true
}

// convertBBox 校验 0..1000 坐标、纠正反向框、拒绝零面积，返回 0..1 归一化坐标。
func convertBBox(x1, y1, x2, y2 int) ([4]float64, bool) {
	for _, c := range []int{x1, y1, x2, y2} {
		if c < 0 || c > 1000 {
			return [4]float64{}, false
		}
	}
	if x2 < x1 {
		x1, x2 = x2, x1
	}
	if y2 < y1 {
		y1, y2 = y2, y1
	}
	if x1 == x2 || y1 == y2 {
		return [4]float64{}, false
	}
	return [4]float64{
		float64(x1) / 1000, float64(y1) / 1000,
		float64(x2) / 1000, float64(y2) / 1000,
	}, true
}

func parseAngle(tail string) (int, bool) {
	for _, t := range angleTokens {
		if strings.Contains(tail, t.token) {
			return t.angle, true
		}
	}
	return 0, false
}

// deduplicate 按 (类型, 角度) 分组做 IoU 抑制，保留首次出现者与原始顺序。
func deduplicate(blocks []Block, iouThreshold float64) []Block {
	type key struct {
		typ   string
		angle int
		set   bool
	}
	kept := make([]Block, 0, len(blocks))
	groups := make(map[key][]int) // 已保留块在 kept 中的下标
	for _, b := range blocks {
		k := key{b.Type, b.Angle, b.AngleSet}
		drop := false
		for _, idx := range groups[k] {
			if iou(b.BBox, kept[idx].BBox) > iouThreshold {
				drop = true
				break
			}
		}
		if drop {
			continue
		}
		groups[k] = append(groups[k], len(kept))
		kept = append(kept, b)
	}
	return kept
}

// filterTableInternal 剔除被 table 框覆盖比例 >= threshold 的
// text/equation/equation_block 块（表格内部文字由表格识别统一处理）。
func filterTableInternal(blocks []Block, threshold float64) []Block {
	covered := coveredIndices(blocks,
		map[string]struct{}{TypeText: {}, TypeEquation: {}, TypeEquationBlock: {}},
		map[string]struct{}{TypeTable: {}},
		threshold)
	if len(covered) == 0 {
		return blocks
	}
	out := make([]Block, 0, len(blocks)-len(covered))
	for i, b := range blocks {
		if _, skip := covered[i]; !skip {
			out = append(out, b)
		}
	}
	return out
}

// coveredIndices 返回 candidate 块中被任一 container 块覆盖比例
// >= threshold 的下标集合。
func coveredIndices(blocks []Block, candidates, containers map[string]struct{}, threshold float64) map[int]struct{} {
	var containerIdx []int
	for i, b := range blocks {
		if _, ok := containers[b.Type]; ok {
			containerIdx = append(containerIdx, i)
		}
	}
	covered := make(map[int]struct{})
	if len(containerIdx) == 0 {
		return covered
	}
	for i, b := range blocks {
		if _, ok := candidates[b.Type]; !ok {
			continue
		}
		for _, ci := range containerIdx {
			if ci == i {
				continue
			}
			if bboxCoverRatio(b.BBox, blocks[ci].BBox) >= threshold {
				covered[i] = struct{}{}
				break
			}
		}
	}
	return covered
}

// bboxCoverRatio 返回 inner 面积中被 outer 覆盖的比例。
func bboxCoverRatio(inner, outer [4]float64) float64 {
	innerArea := maxF(0, inner[2]-inner[0]) * maxF(0, inner[3]-inner[1])
	if innerArea == 0 {
		return 0
	}
	return bboxIntersectionArea(inner, outer) / innerArea
}

func iou(a, b [4]float64) float64 {
	areaA := maxF(0, a[2]-a[0]) * maxF(0, a[3]-a[1])
	areaB := maxF(0, b[2]-b[0]) * maxF(0, b[3]-b[1])
	inter := bboxIntersectionArea(a, b)
	union := areaA + areaB - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

func bboxIntersectionArea(a, b [4]float64) float64 {
	x1 := math.Max(a[0], b[0])
	y1 := math.Max(a[1], b[1])
	x2 := math.Min(a[2], b[2])
	y2 := math.Min(a[3], b[3])
	return maxF(0, x2-x1) * maxF(0, y2-y1)
}

func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
