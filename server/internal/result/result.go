// Package result 定义文档解析结果的对外 schema。
package result

import "encoding/json"

// Block 类型常量。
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

// Block 是从页 markdown 确定性解析出的布局块。
// bbox 为归一化坐标 [x0,y0,x1,y1]（相对页面宽高，0..1）；
// 两阶段管线（Layout Detection）填充真实坐标，单阶段回退时由
// markdown 解析得到，值为 null。
type Block struct {
	ID       string          `json:"id"`               // p{页}-b{序号}
	Type     string          `json:"type"`             // heading|paragraph|list|table|formula|code|image|quote|hr
	Level    int             `json:"level,omitempty"`  // 仅 heading
	Markdown string          `json:"markdown"`         // 原始片段（表格=管道表原文，公式=$$…$$原文）
	Text     string          `json:"text"`             // 去标记纯文本（检索/RAG 用）
	Format   string          `json:"format,omitempty"` // table: pipe|html|otsl；formula: latex
	Latex    string          `json:"latex,omitempty"`
	Ordered  *bool           `json:"ordered,omitempty"`
	BBox     json.RawMessage `json:"bbox"`  // null 或 [x0,y0,x1,y1]
	Order    int             `json:"order"` // 页内阅读序，从 0 起
}

// Page 是单页解析结果。
type Page struct {
	Index    int      `json:"index"` // 0 起
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Markdown string   `json:"markdown"`
	Blocks   []Block  `json:"blocks"`
	Warnings []string `json:"warnings,omitempty"`
}

// Meta 是文档级元信息。
type Meta struct {
	Filename   string   `json:"filename"`
	Pages      int      `json:"pages"`
	Backend    string   `json:"backend"`
	DurationMS int64    `json:"duration_ms"`
	Model      string   `json:"model"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Image 是解析过程中抽取的图片素材（图/图表裁剪图）。
// 仅用于产物打包（zip 中的 images/ 目录），不进入 middle_json schema。
type Image struct {
	Name string `json:"-"`
	Data []byte `json:"-"`
}

// Document 是一次解析任务的完整结果。
type Document struct {
	Meta         Meta    `json:"meta"`
	FullMarkdown string  `json:"full_markdown"`
	Pages        []Page  `json:"pages"`
	Images       []Image `json:"-"`
}
