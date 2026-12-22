package mineru

import (
	"regexp"
	"strings"
)

// This file ports the deterministic formula/text fixes from mineru-vl-utils post_process.
// Only lightweight, reproducibly deterministic fixes are kept; large heuristic fixes such as
// equation_big / equation_left_right are not ported (they do not affect the main flow).

var (
	reDisplayMath   = regexp.MustCompile(`(?s)\\\[(.*?)\\\]`)
	reNumberishMath = regexp.MustCompile(`^[–\d\-,\s]+$`)
	reInlineMath    = regexp.MustCompile(`(?s)\\\((.+?)\\\)`)
	reUnderscores   = regexp.MustCompile(`_{3,}`)
	reDoubleSub     = regexp.MustCompile(`_\s*\{([^{}]|\{[^{}]*\})*\}\s*_\s*\{([^{}]|\{[^{}]*\})*\}`)
	reSpaces        = regexp.MustCompile(`[ \t]+`)
)

func processEquation(content string) string {
	content = tryFixEquationDelimiters(content)
	content = tryFixEquationDoubleSubscript(content)
	content = tryFixEquationEqqcolon(content)
	content = tryFixEquationLeq(content)
	content = tryFixUnbalancedBraces(content)
	return content
}

func processText(content string) string {
	content = tryConvertDisplayToInline(content)
	content = tryFixMacroSpacingInMarkdown(content)
	content = tryMoveUnderscoresOutside(content)
	return content
}

// tryFixEquationDelimiters strips the outer \[ … \] from a formula.
func tryFixEquationDelimiters(latex string) string {
	s := strings.TrimSpace(latex)
	s = strings.TrimPrefix(s, `\[`)
	s = strings.TrimSuffix(s, `\]`)
	return strings.TrimSpace(s)
}

// tryFixEquationDoubleSubscript removes occasional double-subscript forms from the model.
func tryFixEquationDoubleSubscript(latex string) string {
	if !reDoubleSub.MatchString(latex) {
		return latex
	}
	return reDoubleSub.ReplaceAllString(latex, "")
}

func tryFixEquationEqqcolon(latex string) string {
	latex = strings.ReplaceAll(latex, `\eqqcolon`, "=:")
	return strings.ReplaceAll(latex, `\coloneqq`, ":=")
}

// tryFixEquationLeq adds a space after "<" to avoid gluing to following characters.
func tryFixEquationLeq(latex string) string {
	return strings.ReplaceAll(latex, "<", "< ")
}

// tryFixUnbalancedBraces removes unmatched braces (escaped \{ \} do not participate in matching).
func tryFixUnbalancedBraces(latex string) string {
	stack := make([]int, 0, 16)
	unmatched := make(map[int]struct{})
	for i := 0; i < len(latex); i++ {
		c := latex[i]
		if c != '{' && c != '}' {
			continue
		}
		backslashes := 0
		for j := i - 1; j >= 0 && latex[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			continue
		}
		if c == '{' {
			stack = append(stack, i)
		} else if len(stack) > 0 {
			stack = stack[:len(stack)-1]
		} else {
			unmatched[i] = struct{}{}
		}
	}
	for _, i := range stack {
		unmatched[i] = struct{}{}
	}
	if len(unmatched) == 0 {
		return latex
	}
	var sb strings.Builder
	for i := 0; i < len(latex); i++ {
		if _, drop := unmatched[i]; !drop {
			sb.WriteByte(latex[i])
		}
	}
	return sb.String()
}

// tryConvertDisplayToInline converts \[…\] in text to inline formulas:
// pure numbers/indices (e.g. an item number like [1]) keep block-level \[ \]; others become \( \).
func tryConvertDisplayToInline(text string) string {
	locs := reDisplayMath.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text
	}
	var sb strings.Builder
	last := 0
	for _, loc := range locs {
		sb.WriteString(text[last:loc[0]])
		inner := text[loc[2]:loc[3]]
		if reNumberishMath.MatchString(inner) {
			sb.WriteString(`\[` + inner + `\]`)
		} else {
			sb.WriteString(`\(` + inner + `\)`)
		}
		last = loc[1]
	}
	sb.WriteString(text[last:])
	return sb.String()
}

var (
	macroTargets = []string{`\cong`, `\to`, `\times`, `\subset`, `\in`}
	macroKnown   = map[string]struct{}{`\top`: {}, `\int`: {}, `\inf`: {}}
)

// tryFixMacroSpacingInMarkdown fixes only macro/letter gluing inside \( … \)
// (e.g. \timesX → \times X), avoiding \top/\int/\inf.
func tryFixMacroSpacingInMarkdown(text string) string {
	locs := reInlineMath.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text
	}
	var sb strings.Builder
	last := 0
	for _, loc := range locs {
		sb.WriteString(text[last:loc[0]])
		sb.WriteString(`\(`)
		sb.WriteString(fixMacroSpacing(text[loc[2]:loc[3]]))
		sb.WriteString(`\)`)
		last = loc[1]
	}
	sb.WriteString(text[last:])
	return sb.String()
}

func fixMacroSpacing(text string) string {
	for _, macro := range macroTargets {
		re := regexp.MustCompile(regexp.QuoteMeta(macro) + `([a-zA-Z])`)
		locs := re.FindAllStringSubmatchIndex(text, -1)
		if len(locs) == 0 {
			continue
		}
		var sb strings.Builder
		last := 0
		for _, loc := range locs {
			letterIdx := loc[2]
			letterEnd := loc[3]
			// (?![a-zA-Z]): if a letter follows the letter, it is not a standalone macro name; keep as-is.
			if letterEnd < len(text) && isASCIILetter(text[letterEnd]) {
				continue
			}
			if _, known := macroKnown[macro+text[letterIdx:letterEnd]]; known {
				continue
			}
			sb.WriteString(text[last:loc[0]])
			sb.WriteString(macro)
			sb.WriteByte(' ')
			sb.WriteString(text[letterIdx:letterEnd])
			last = loc[1]
		}
		sb.WriteString(text[last:])
		text = sb.String()
	}
	return text
}

func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// tryMoveUnderscoresOutside moves runs of 3+ underscores in inline formulas outside the formula,
// wrapping the remaining fragments in \( \) again.
func tryMoveUnderscoresOutside(text string) string {
	locs := reInlineMath.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text
	}
	var sb strings.Builder
	last := 0
	for _, loc := range locs {
		inner := text[loc[2]:loc[3]]
		parts := splitKeepingSeparators(inner, reUnderscores)
		if len(parts) == 1 {
			continue // no consecutive underscores: keep the original match
		}
		var out []string
		for _, p := range parts {
			if reUnderscores.FindString(p) == p && p != "" {
				out = append(out, p)
			} else if strings.TrimSpace(p) != "" {
				out = append(out, `\(`+p+`\)`)
			}
		}
		sb.WriteString(text[last:loc[0]])
		sb.WriteString(strings.Join(out, " "))
		last = loc[1]
	}
	sb.WriteString(text[last:])
	return sb.String()
}

func splitKeepingSeparators(s string, re *regexp.Regexp) []string {
	locs := re.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return []string{s}
	}
	out := make([]string, 0, len(locs)*2+1)
	last := 0
	for _, loc := range locs {
		out = append(out, s[last:loc[0]])
		out = append(out, s[loc[0]:loc[1]])
		last = loc[1]
	}
	out = append(out, s[last:])
	return out
}
