package mineru

import (
	"encoding/json"
	"html"
	"regexp"
	"strings"

	"mineru/server/internal/result"
)

// ResultBlocks maps post-processed layout blocks to the public result.Block:
// the real normalized bbox is filled in; tables keep HTML and formulas keep LaTeX.
// image/chart are emitted whenever there is an image asset, even without recognized content (Markdown is the image reference).
func ResultBlocks(blocks []Block, pageIndex int) []result.Block {
	out := make([]result.Block, 0, len(blocks))
	for _, b := range blocks {
		content := strings.TrimSpace(b.Content)
		isVisual := (b.Type == TypeImage || b.Type == TypeChart) && b.ImageName != ""
		if content == "" && !isVisual {
			continue
		}
		typ, level := resultType(b.Type)
		md := content
		if isVisual {
			md = BlockMarkdown(b)
		}
		rb := result.Block{
			ID:       "",
			Type:     typ,
			Level:    level,
			Markdown: md,
			Order:    len(out),
			BBox:     marshalBBox(b.BBox),
		}
		switch typ {
		case result.BlockTable:
			rb.Text = htmlToText(b.Content)
			if strings.HasPrefix(strings.ToLower(content), "<table") {
				rb.Format = "html"
			} else {
				rb.Format = "otsl"
			}
		case result.BlockFormula:
			rb.Text = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(content, "$$"), "$$"))
			rb.Format = "latex"
			rb.Latex = rb.Text
		case result.BlockHeading:
			rb.Text = strings.TrimSpace(content)
		case result.BlockImage:
			rb.Text = content
		default:
			rb.Text = content
		}
		rb.ID = "p" + itoa(pageIndex) + "-b" + itoa(len(out))
		out = append(out, rb)
	}
	return out
}

func resultType(t string) (string, int) {
	switch t {
	case TypeDocTitle:
		return result.BlockHeading, 1
	case TypeTitle, TypeParagraphTitle:
		return result.BlockHeading, 2
	case TypeTable:
		return result.BlockTable, 0
	case TypeEquation:
		return result.BlockFormula, 0
	case TypeImage, TypeChart:
		return result.BlockImage, 0
	case TypeCode, TypeAlgorithm:
		return result.BlockCode, 0
	case TypeList:
		return result.BlockList, 0
	default:
		return result.BlockParagraph, 0
	}
}

func marshalBBox(b [4]float64) json.RawMessage {
	data, err := json.Marshal(b)
	if err != nil {
		return json.RawMessage("null")
	}
	return data
}

var reHTMLTag = regexp.MustCompile(`<[^>]*>`)

// htmlToText extracts plain text from table HTML (cells separated by spaces, rows by newlines).
func htmlToText(s string) string {
	s = strings.ReplaceAll(s, "</td>", " ")
	s = strings.ReplaceAll(s, "</th>", " ")
	s = strings.ReplaceAll(s, "</tr>", "\n")
	s = reHTMLTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.Join(strings.Fields(lines[i]), " ")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
