// Package result defines the external schema of document parse results.
package result

import "encoding/json"

// Block type constants.
const (
	BlockHeading   = "heading"
	BlockParagraph = "paragraph"
	BlockList      = "list"
	BlockTable     = "table"
	BlockFormula   = "formula"
	BlockCode      = "code"
	BlockImage     = "image"
	BlockQuote     = "quote"
	BlockHR        = "hr"
)

// Block is a layout block deterministically parsed from the page markdown.
// bbox is normalized coordinates [x0,y0,x1,y1] (relative to page width/height, 0..1); the
// two-stage pipeline (Layout Detection) fills in real coordinates, while the single-stage
// fallback obtains it from markdown parsing, with a value of null.
type Block struct {
	ID       string          `json:"id"`               // p{page}-b{index}
	Type     string          `json:"type"`             // heading|paragraph|list|table|formula|code|image|quote|hr
	Level    int             `json:"level,omitempty"`  // heading only
	Markdown string          `json:"markdown"`         // raw snippet (table = original pipe table, formula = original $$…$$)
	Text     string          `json:"text"`             // plain text with markup removed (for retrieval/RAG)
	Format   string          `json:"format,omitempty"` // table: pipe|html|otsl; formula: latex
	Latex    string          `json:"latex,omitempty"`
	Ordered  *bool           `json:"ordered,omitempty"`
	BBox     json.RawMessage `json:"bbox"`  // null or [x0,y0,x1,y1]
	Order    int             `json:"order"` // reading order within the page, starting at 0
}

// Page is the parse result of a single page.
type Page struct {
	Index    int      `json:"index"` // starting at 0
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Markdown string   `json:"markdown"`
	Blocks   []Block  `json:"blocks"`
	Warnings []string `json:"warnings,omitempty"`
}

// Meta is document-level metadata.
type Meta struct {
	Filename   string   `json:"filename"`
	Pages      int      `json:"pages"`
	Backend    string   `json:"backend"`
	DurationMS int64    `json:"duration_ms"`
	Model      string   `json:"model"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Image is an image asset extracted during parsing (a figure/chart crop).
// Only used for artifact packaging (the images/ directory in the zip); it is not part of the
// middle_json schema.
type Image struct {
	Name string `json:"-"`
	Data []byte `json:"-"`
}

// Document is the complete result of one parse job.
type Document struct {
	Meta         Meta    `json:"meta"`
	FullMarkdown string  `json:"full_markdown"`
	Pages        []Page  `json:"pages"`
	Images       []Image `json:"-"`
}
