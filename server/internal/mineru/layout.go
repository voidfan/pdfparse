package mineru

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// layoutBoxRe corresponds to mineru-vl-utils' _layout_re:
// <|box_start|>x1 y1 x2 y2<|box_end|><|ref_start|>type<|ref_end|>
// The optional rotation token and trailing description that follow are sliced out by the caller from the match range.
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

// ParseLayout parses the layout detection token stream into layout blocks and performs MinerU's two-step cleanup:
// same-type same-angle IoU dedup, and removal of text/equation blocks fully covered by a table.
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
			// Inline formulas do not become standalone blocks (consistent with upstream).
			continue
		}
		if !ValidType(typ) {
			warnings = append(warnings, fmt.Sprintf("layout output has unknown block type %q", typ))
			continue
		}

		// Tail = content after this block's ref_end and before the next box_start,
		// containing the optional rotation token and merge_prev marker.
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

// convertBBox validates 0..1000 coords, fixes reversed boxes, rejects zero area, and returns 0..1 normalized coords.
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

// deduplicate suppresses IoU within (type, angle) groups, keeping the first occurrence and original order.
func deduplicate(blocks []Block, iouThreshold float64) []Block {
	type key struct {
		typ   string
		angle int
		set   bool
	}
	kept := make([]Block, 0, len(blocks))
	groups := make(map[key][]int) // indices of kept blocks within kept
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

// filterTableInternal removes text/equation/equation_block blocks whose coverage by a table box is >= threshold
// (text inside tables is handled by table recognition).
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

// coveredIndices returns the set of candidate block indices whose coverage by any container block
// is >= threshold.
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

// bboxCoverRatio returns the fraction of inner's area covered by outer.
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
