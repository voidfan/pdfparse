package mineru

import "testing"

func TestPostProcessTableToHTML(t *testing.T) {
	blocks := []Block{{Type: TypeTable, BBox: [4]float64{0, 0, 1, 0.2}, Content: "<fcel>A<fcel>B<nl><fcel>1<fcel>2<nl>"}}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 1 || got[0].Type != TypeTable {
		t.Fatalf("blocks = %+v", got)
	}
	want := "<table><tr><td>A</td><td>B</td></tr><tr><td>1</td><td>2</td></tr></table>"
	if got[0].Content != want {
		t.Errorf("content = %s\nwant %s", got[0].Content, want)
	}
}

func TestPostProcessListItemBecomesText(t *testing.T) {
	blocks := []Block{{Type: TypeListItem, Content: "- item"}}
	got := PostProcess(blocks, DefaultPostOptions())
	if got[0].Type != TypeText {
		t.Errorf("type = %s, want text", got[0].Type)
	}
}

func TestPostProcessDropsNonTextPlaceholder(t *testing.T) {
	blocks := []Block{
		{Type: TypeText, Content: "[Non-Text]"},
		{Type: TypeHeader, Content: "[Non-Text]"},
		{Type: TypeImage, Content: "[Non-Text]"},
		{Type: TypeText, Content: "keep"},
	}
	got := PostProcess(blocks, PostOptions{})
	if len(got) != 3 {
		t.Fatalf("blocks = %d, want 3: %+v", len(got), got)
	}
	if got[0].Type != TypeHeader || got[0].Content != "" {
		t.Errorf("header = %+v, want empty content", got[0])
	}
	if got[1].Type != TypeImage {
		t.Errorf("image = %+v, want kept (protected)", got[1])
	}
	if got[2].Content != "keep" {
		t.Errorf("last = %+v", got[2])
	}
}

func TestPostProcessEquationBrackets(t *testing.T) {
	blocks := []Block{{Type: TypeEquation, Content: `E = mc^2`}}
	got := PostProcess(blocks, DefaultPostOptions())
	want := "$$\nE = mc^2\n$$"
	if got[0].Content != want {
		t.Errorf("content = %q, want %q", got[0].Content, want)
	}
}

func TestPostProcessDropsEquationBlock(t *testing.T) {
	blocks := []Block{
		{Type: TypeEquationBlock, BBox: [4]float64{0, 0, 1, 1}, Content: ""},
		{Type: TypeText, Content: "x"},
	}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 1 || got[0].Type != TypeText {
		t.Errorf("blocks = %+v", got)
	}
}

func TestPostProcessCombinesEquationBlock(t *testing.T) {
	blocks := []Block{
		{Type: TypeEquationBlock, BBox: [4]float64{0, 0, 1, 0.5}},
		{Type: TypeEquation, BBox: [4]float64{0.1, 0.1, 0.9, 0.2}, Content: `a=b`},
		{Type: TypeEquation, BBox: [4]float64{0.1, 0.3, 0.9, 0.4}, Content: `c=d`},
	}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 1 {
		t.Fatalf("blocks = %+v", got)
	}
	if got[0].Type != TypeEquation || got[0].BBox != [4]float64{0, 0, 1, 0.5} {
		t.Errorf("combined = %+v", got[0])
	}
	if want := "$$\n\\begin{array}{l} a=b \\\\ c=d \\\\ \\end{array}\n$$"; got[0].Content != want {
		t.Errorf("content = %q\nwant %q", got[0].Content, want)
	}
}

func TestPostProcessSimpleSkipsEquationBrackets(t *testing.T) {
	blocks := []Block{{Type: TypeEquation, Content: `x`}}
	got := PostProcess(blocks, PostOptions{Simple: true})
	if got[0].Content != "x" {
		t.Errorf("content = %q, want unchanged", got[0].Content)
	}
}

func TestPostProcessImageAnalysisPureTable(t *testing.T) {
	blocks := []Block{{Type: TypeImage, Content: "<|class_start|>pure_table<|class_end|>" +
		"<|content_start|>| A | B |\n| --- | --- |\n| 1 | 2 |<|content_end|>"}}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 1 || got[0].Type != TypeTable {
		t.Fatalf("blocks = %+v", got)
	}
	want := "<table><tr><th>A</th><th>B</th></tr><tr><td>1</td><td>2</td></tr></table>"
	if got[0].Content != want {
		t.Errorf("content = %s\nwant %s", got[0].Content, want)
	}
}

func TestMarkdownMergePrev(t *testing.T) {
	cases := []struct {
		name   string
		blocks []Block
		want   string
	}{
		{
			name: "latin adds space",
			blocks: []Block{
				{Type: TypeText, Content: "hello"},
				{Type: TypeText, Content: "world", MergePrev: true},
			},
			want: "hello world",
		},
		{
			name: "cjk no space",
			blocks: []Block{
				{Type: TypeText, Content: "\u4f60\u597d"},
				{Type: TypeText, Content: "\u4e16\u754c", MergePrev: true},
			},
			want: "\u4f60\u597d\u4e16\u754c",
		},
		{
			name: "separate blocks join with blank line",
			blocks: []Block{
				{Type: TypeTitle, Content: "# T"},
				{Type: TypeText, Content: "a"},
				{Type: TypeText, Content: "b"},
			},
			want: "# T\n\na\n\nb",
		},
	}
	for _, c := range cases {
		if got := Markdown(c.blocks); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPrepareExtractSkipsContainersAndImages(t *testing.T) {
	blocks := []Block{
		{Type: TypeImageBlock, BBox: [4]float64{0, 0, 1, 0.5}},
		{Type: TypeImage, BBox: [4]float64{0.1, 0.1, 0.9, 0.4}},
		{Type: TypeTable, BBox: [4]float64{0, 0.5, 1, 0.9}},
		{Type: TypeText, BBox: [4]float64{0, 0.9, 1, 0.95}},
		{Type: TypeList, BBox: [4]float64{0, 0.95, 1, 1}},
	}
	kept, tasks := PrepareExtract(blocks, DefaultOptions())
	if len(kept) != 5 {
		t.Fatalf("kept = %d", len(kept))
	}
	// Default image_analysis=false: only table and text are recognized.
	if len(tasks) != 2 {
		t.Fatalf("tasks = %+v, want 2", tasks)
	}
	if kept[tasks[0].Index].Type != TypeTable {
		t.Errorf("first task = %+v", kept[tasks[0].Index])
	}
	if kept[tasks[1].Index].Type != TypeText {
		t.Errorf("second task = %+v", kept[tasks[1].Index])
	}
}

func TestPrepareExtractImageAnalysisOptIn(t *testing.T) {
	blocks := []Block{
		{Type: TypeImage, BBox: [4]float64{0.1, 0.1, 0.9, 0.4}},
	}
	opts := DefaultOptions()
	opts.ImageAnalysis = true
	opts.ImageAnalysisImages = true
	_, tasks := PrepareExtract(blocks, opts)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v", tasks)
	}
}

func TestPrepareExtractImageAnalysisChartsOnlyByDefault(t *testing.T) {
	blocks := []Block{
		{Type: TypeImage, BBox: [4]float64{0.1, 0.1, 0.4, 0.4}},
		{Type: TypeChart, BBox: [4]float64{0.5, 0.1, 0.9, 0.4}},
	}
	opts := DefaultOptions()
	opts.ImageAnalysis = true
	_, tasks := PrepareExtract(blocks, opts)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v, want only the chart", tasks)
	}
	if got := blocks[tasks[0].Index].Type; got != TypeChart {
		t.Errorf("analyzed block type = %s, want %s", got, TypeChart)
	}
}

func TestPrepareExtractKeepsImageCaptionWhenImageNotAnalyzed(t *testing.T) {
	blocks := []Block{
		{Type: TypeImage, BBox: [4]float64{0.1, 0.1, 0.9, 0.4}},
		{Type: TypeImageCaption, BBox: [4]float64{0.1, 0.41, 0.9, 0.45}, Content: "Fig. 1 caption"},
	}
	opts := DefaultOptions()
	opts.ImageAnalysis = true // charts only
	kept, _ := PrepareExtract(blocks, opts)
	found := false
	for _, b := range kept {
		if b.Type == TypeImageCaption && b.Content == "Fig. 1 caption" {
			found = true
		}
	}
	if !found {
		t.Errorf("image caption was dropped although the image is not analyzed: %+v", kept)
	}
}

func TestPrepareExtractSkipsParatextRecognition(t *testing.T) {
	blocks := []Block{
		{Type: TypeHeader, BBox: [4]float64{0, 0, 1, 0.05}},
		{Type: TypeText, BBox: [4]float64{0, 0.1, 1, 0.2}},
		{Type: TypePageNumber, BBox: [4]float64{0.4, 0.95, 0.6, 1}},
		{Type: TypeFootnote, BBox: [4]float64{0, 0.9, 1, 0.93}},
	}
	kept, tasks := PrepareExtract(blocks, DefaultOptions())
	if len(kept) != 4 {
		t.Fatalf("kept = %d, want 4 (blocks are still rendered/dropped later)", len(kept))
	}
	if len(tasks) != 1 || kept[tasks[0].Index].Type != TypeText {
		t.Fatalf("tasks = %+v, want only text", tasks)
	}

	opts := DefaultOptions()
	opts.SkipParatext = false
	if _, tasks := PrepareExtract(blocks, opts); len(tasks) != 4 {
		t.Errorf("SkipParatext=false tasks = %d, want 4", len(tasks))
	}
}
