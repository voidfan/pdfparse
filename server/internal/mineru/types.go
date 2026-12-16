// Package mineru 移植 MinerU（mineru-vl-utils MinerUClient）的版面处理层：
//
//	布局检测输出解析 → 区域裁剪规划 → 按块类型识别 → 后处理 → markdown 组装
//
// 模型推理本身仍由 infer.InferenceBackend 完成，本包只负责提示词选择、
// bbox/角度/合并等协议解析与确定性后处理。
package mineru

// MinerU 版面块类型（与 mineru-vl-utils structs.BlockType 对齐）。
const (
	TypeText           = "text"
	TypeTitle          = "title"
	TypeDocTitle       = "doc_title"
	TypeParagraphTitle = "paragraph_title"
	TypeTable          = "table"
	TypeEquation       = "equation"
	TypeFormulaNumber  = "formula_number"
	TypeCode           = "code"
	TypeAlgorithm      = "algorithm"
	TypeAsideText      = "aside_text"
	TypeRefText        = "ref_text"
	TypeIndex          = "index"
	TypePhonetic       = "phonetic"
	TypeListItem       = "list_item"
	TypeTableCaption   = "table_caption"
	TypeImageCaption   = "image_caption"
	TypeCodeCaption    = "code_caption"
	TypeCaption        = "caption"
	TypeTableFootnote  = "table_footnote"
	TypeImageFootnote  = "image_footnote"
	TypeFootnote       = "footnote"
	TypeHeader         = "header"
	TypeFooter         = "footer"
	TypePageNumber     = "page_number"
	TypePageFootnote   = "page_footnote"
	TypeImage          = "image"
	TypeChart          = "chart"
	TypeList           = "list"
	TypeImageBlock     = "image_block"
	TypeEquationBlock  = "equation_block"
	TypeUnknown        = "unknown"
)

// blockTypes 是布局检测允许输出的类型集合。
var blockTypes = map[string]struct{}{
	TypeText: {}, TypeTitle: {}, TypeDocTitle: {}, TypeParagraphTitle: {},
	TypeTable: {}, TypeEquation: {}, TypeFormulaNumber: {}, TypeCode: {},
	TypeAlgorithm: {}, TypeAsideText: {}, TypeRefText: {}, TypeIndex: {},
	TypePhonetic: {}, TypeListItem: {}, TypeTableCaption: {},
	TypeImageCaption: {}, TypeCodeCaption: {}, TypeCaption: {},
	TypeTableFootnote: {}, TypeImageFootnote: {}, TypeFootnote: {},
	TypeHeader: {}, TypeFooter: {}, TypePageNumber: {}, TypePageFootnote: {},
	TypeImage: {}, TypeChart: {}, TypeList: {}, TypeImageBlock: {},
	TypeEquationBlock: {}, TypeUnknown: {},
}

// ValidType 报告 t 是否为合法版面块类型。
func ValidType(t string) bool {
	_, ok := blockTypes[t]
	return ok
}

// imageAnalysisTypes 是可通过图像分析模型进一步识别的视觉块。
var imageAnalysisTypes = map[string]struct{}{TypeImage: {}, TypeChart: {}}

// paratextTypes 是版面页边元素（页眉/页脚/页码/脚注等）。
// 对齐 MinerU renderer 的 DEFAULT 展示模式时会被隐藏；footnote/page_footnote
// 与旧版服务一致一并隐藏。
var paratextTypes = map[string]struct{}{
	TypeHeader: {}, TypeFooter: {}, TypePageNumber: {},
	TypeAsideText: {}, TypePageFootnote: {}, TypeFootnote: {},
	TypeUnknown: {},
}

// Block 是一个版面块。BBox 为归一化坐标 [x1,y1,x2,y2]（0..1）。
type Block struct {
	Type      string
	BBox      [4]float64
	Angle     int  // 0/90/180/270；0 也表示未标注
	AngleSet  bool // 上游是否显式给出了 <|rotate_*|> 记号
	Content   string
	MergePrev bool   // 仅 text：续接上一段
	SubType   string // image/chart 分析出的子类型（line/bar/scatter/…）
	// ImageName 是 image/chart 裁剪图的文件名（不含 images/ 目录），
	// 由管线抽取素材时写入；Markdown 用它输出 ![](images/<name>) 引用。
	ImageName string
}

// Options 是版面解析/裁剪规划参数，默认值与 mineru-vl-utils 一致。
type Options struct {
	// DedupIoU 是同类型同角度框的去重 IoU 阈值。
	DedupIoU float64
	// InternalBlockThreshold 是表格内部块/图片内标题的覆盖率阈值。
	InternalBlockThreshold float64
	// ImageAnalysis 打开后 image/chart 也会送入 "Image Analysis:"。
	ImageAnalysis bool
	// ImageAnalysisImages 决定普通 image 块是否也做图像分析。默认 false：
	// 只分析 chart，装饰性照片/截图不会进入 VLM（这类图片容易被幻觉成文本）。
	ImageAnalysisImages bool
	// ImageAnalysisMinBlockSize/MinBlockArea 是 image/chart 参与分析的最小尺寸。
	ImageAnalysisMinBlockSize float64
	ImageAnalysisMinBlockArea float64
	// SkipParatext 为 true 时，最终会被 renderer 隐藏的页面辅助块
	//（header/footer/page_number/aside_text/footnote/page_footnote）
	// 不再送入识别，省掉无用的推理调用。
	SkipParatext bool
}

// DefaultOptions 返回 MinerU 上游默认值。
func DefaultOptions() Options {
	return Options{
		DedupIoU:                  0.9,
		InternalBlockThreshold:    0.9,
		ImageAnalysis:             false,
		ImageAnalysisMinBlockSize: 0.1,
		ImageAnalysisMinBlockArea: 0.01,
		// 与 PostProcess 默认 AbandonParatext=true 对应：这些块识别了也会被丢弃。
		SkipParatext: true,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.DedupIoU <= 0 {
		o.DedupIoU = d.DedupIoU
	}
	if o.InternalBlockThreshold <= 0 {
		o.InternalBlockThreshold = d.InternalBlockThreshold
	}
	if o.ImageAnalysisMinBlockSize <= 0 {
		o.ImageAnalysisMinBlockSize = d.ImageAnalysisMinBlockSize
	}
	if o.ImageAnalysisMinBlockArea <= 0 {
		o.ImageAnalysisMinBlockArea = d.ImageAnalysisMinBlockArea
	}
	return o
}
