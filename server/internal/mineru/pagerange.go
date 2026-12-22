package mineru

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// PageRangeError represents a page range syntax or bounds error (corresponding to MinerU's
// invalid_page_range / InvalidRequestError).
type PageRangeError struct {
	Message string
}

func (e *PageRangeError) Error() string { return e.Message }

// NormalizePageRange validates and normalizes the page range in a request:
// an empty string or "all" means the whole document; supports "1-5,8", open ranges "5-" (to the last page),
// and reversed page numbers "r3-r1" (r1 is the last page). The returned string preserves entry order.
func NormalizePageRange(raw string) (string, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "", nil
	}
	if s == "all" {
		return "all", nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", raw)}
		}
		norm, err := normalizeToken(part)
		if err != nil {
			return "", err
		}
		out = append(out, norm)
	}
	return strings.Join(out, ","), nil
}

func normalizeToken(tok string) (string, error) {
	if strings.HasPrefix(tok, "r") {
		// rN or rA-rB: both sides must carry the r prefix.
		a, b, isRange := splitRange(tok)
		a = strings.TrimPrefix(a, "r")
		if _, err := parsePositive(a); err != nil {
			return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", tok)}
		}
		if !isRange {
			return "r" + strconv.Itoa(mustAtoi(a)), nil
		}
		if !strings.HasPrefix(b, "r") {
			return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", tok)}
		}
		b = strings.TrimPrefix(b, "r")
		if _, err := parsePositive(b); err != nil {
			return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", tok)}
		}
		return "r" + strconv.Itoa(mustAtoi(a)) + "-r" + strconv.Itoa(mustAtoi(b)), nil
	}
	a, b, isRange := splitRange(tok)
	n1, err := parsePositive(a)
	if err != nil {
		return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", tok)}
	}
	if !isRange {
		return strconv.Itoa(n1), nil
	}
	if b == "" {
		// Open range "5-": from page 5 to the last page.
		return strconv.Itoa(n1) + "-", nil
	}
	n2, err := parsePositive(b)
	if err != nil {
		return "", &PageRangeError{Message: fmt.Sprintf("invalid page range %q", tok)}
	}
	if n1 > n2 {
		n1, n2 = n2, n1
	}
	return strconv.Itoa(n1) + "-" + strconv.Itoa(n2), nil
}

// splitRange splits "a" / "a-b" and reports whether a hyphen is present.
func splitRange(tok string) (a, b string, isRange bool) {
	if i := strings.IndexByte(tok, '-'); i >= 0 {
		return tok[:i], tok[i+1:], true
	}
	return tok, "", false
}

func parsePositive(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid page number %q", s)
	}
	return n, nil
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// ParsePageRange parses a page range into sorted, deduplicated 0-based page indices.
// pageCount is used for bounds checks and rN conversion.
func ParsePageRange(raw string, pageCount int) ([]int, error) {
	if pageCount <= 0 {
		return nil, &PageRangeError{Message: "document has no pages"}
	}
	norm, err := NormalizePageRange(raw)
	if err != nil {
		return nil, err
	}
	if norm == "" || norm == "all" {
		out := make([]int, pageCount)
		for i := range out {
			out[i] = i
		}
		return out, nil
	}

	set := make(map[int]struct{})
	for _, tok := range strings.Split(norm, ",") {
		reversed := strings.HasPrefix(tok, "r")
		a, b, isRange := splitRange(tok)
		a = strings.TrimPrefix(a, "r")
		start, _ := strconv.Atoi(a)
		end := start
		if isRange {
			b = strings.TrimPrefix(b, "r")
			if b == "" {
				end = pageCount // open range "5-"
			} else {
				end, _ = strconv.Atoi(b)
			}
		}
		if reversed {
			start, end = pageCount-start+1, pageCount-end+1
		}
		if start > end {
			start, end = end, start
		}
		if start < 1 || end > pageCount {
			return nil, &PageRangeError{Message: fmt.Sprintf(
				"page range %q is out of bounds for %d pages", tok, pageCount)}
		}
		for p := start; p <= end; p++ {
			set[p-1] = struct{}{}
		}
	}

	out := make([]int, 0, len(set))
	for i := range set {
		out = append(out, i)
	}
	sort.Ints(out)
	return out, nil
}

// FormatPageRange formats 0-based page indices as a 1-based page range like "1-3,5".
func FormatPageRange(indexes []int) string {
	if len(indexes) == 0 {
		return ""
	}
	nums := make([]int, len(indexes))
	for i, idx := range indexes {
		nums[i] = idx + 1
	}
	sort.Ints(nums)
	var parts []string
	for i := 0; i < len(nums); {
		j := i
		for j+1 < len(nums) && nums[j+1] == nums[j]+1 {
			j++
		}
		if i == j {
			parts = append(parts, strconv.Itoa(nums[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", nums[i], nums[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

// CountPageRange counts pages covered by a page range; returns -1 when the document page count cannot be determined statically.
func CountPageRange(raw string) int {
	norm, err := NormalizePageRange(raw)
	if err != nil || norm == "" || norm == "all" {
		return -1
	}
	set := make(map[int]struct{})
	for _, tok := range strings.Split(norm, ",") {
		if strings.HasPrefix(tok, "r") {
			return -1 // depends on document page count
		}
		a, b, isRange := splitRange(tok)
		if isRange && b == "" {
			return -1 // open range depends on document page count
		}
		start, _ := strconv.Atoi(a)
		end := start
		if isRange {
			end, _ = strconv.Atoi(b)
		}
		if start > end {
			start, end = end, start
		}
		for p := start; p <= end; p++ {
			set[p] = struct{}{}
		}
	}
	return len(set)
}
