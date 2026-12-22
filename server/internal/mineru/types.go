// Package mineru ports MinerU's (mineru-vl-utils MinerUClient) layout processing layer:
//
//	layout detection output parsing → region crop planning → per-block-type recognition → post-processing → markdown assembly
//
// Model inference itself is still done by infer.InferenceBackend; this package only handles prompt selection,
// protocol parsing (bbox/angle/merge), and deterministic post-processing.
package mineru

// MinerU layout block types (aligned with mineru-vl-utils structs.BlockType).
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

// blockTypes is the set of types layout detection may output.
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

// ValidType reports whether t is a valid layout block type.
func ValidType(t string) bool {
	_, ok := blockTypes[t]
	return ok
}

// imageAnalysisTypes are visual blocks that can be further recognized by the image analysis model.
var imageAnalysisTypes = map[string]struct{}{TypeImage: {}, TypeChart: {}}

// paratextTypes are page furniture elements (header/footer/page number/footnote, etc.).
// They are hidden when matching MinerU renderer's DEFAULT display mode; footnote/page_footnote
// are also hidden, consistent with the legacy service.
var paratextTypes = map[string]struct{}{
	TypeHeader: {}, TypeFooter: {}, TypePageNumber: {},
	TypeAsideText: {}, TypePageFootnote: {}, TypeFootnote: {},
	TypeUnknown: {},
}

// Block is a layout block. BBox is normalized coordinates [x1,y1,x2,y2] (0..1).
type Block struct {
	Type      string
	BBox      [4]float64
	Angle     int  // 0/90/180/270; 0 also means unset
	AngleSet  bool // whether upstream explicitly provided a <|rotate_*|> token
	Content   string
	MergePrev bool   // text only: continue the previous paragraph
	SubType   string // subtype from image/chart analysis (line/bar/scatter/…)
	// ImageName is the filename of the image/chart crop (without the images/ directory),
	// written when the pipeline extracts assets; Markdown uses it to emit ![](images/<name>) references.
	ImageName string
}

// Options are layout parsing/crop planning params; defaults match mineru-vl-utils.
type Options struct {
	// DedupIoU is the IoU threshold for deduplicating same-type same-angle boxes.
	DedupIoU float64
	// InternalBlockThreshold is the coverage threshold for blocks inside tables / captions inside images.
	InternalBlockThreshold float64
	// When ImageAnalysis is on, image/chart are also sent to "Image Analysis:".
	ImageAnalysis bool
	// ImageAnalysisImages controls whether plain image blocks also get image analysis. Default false:
	// only charts are analyzed, so decorative photos/screenshots do not enter the VLM (such images are easily hallucinated into text).
	ImageAnalysisImages bool
	// ImageAnalysisMinBlockSize/MinBlockArea are the minimum size for image/chart to be analyzed.
	ImageAnalysisMinBlockSize float64
	ImageAnalysisMinBlockArea float64
	// When SkipParatext is true, page furniture blocks that the renderer will hide anyway
	// (header/footer/page_number/aside_text/footnote/page_footnote)
	// are not sent to recognition, avoiding useless inference calls.
	SkipParatext bool
}

// DefaultOptions returns MinerU upstream defaults.
func DefaultOptions() Options {
	return Options{
		DedupIoU:                  0.9,
		InternalBlockThreshold:    0.9,
		ImageAnalysis:             false,
		ImageAnalysisMinBlockSize: 0.1,
		ImageAnalysisMinBlockArea: 0.01,
		// Corresponds to PostProcess's default AbandonParatext=true: these blocks are dropped even if recognized.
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
