package mineru

import (
	"strings"
	"testing"
)

func TestMarkdownTitlePrefix(t *testing.T) {
	blocks := []Block{
		{Type: TypeDocTitle, Content: "A comparative study"},
		{Type: TypeTitle, Content: "1. Introduction"},
		{Type: TypeParagraphTitle, Content: "## 1.1 Method"},
		{Type: TypeText, Content: "body"},
	}
	want := "# A comparative study\n\n## 1. Introduction\n\n## 1.1 Method\n\nbody"
	if got := Markdown(blocks); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMarkdownTrailingEnglishTitleIsLevelOne(t *testing.T) {
	blocks := []Block{
		{Type: TypeDocTitle, Content: "Effects of ultrasonic cleaning and laser conditioning on the antireflection coating threshold"},
		{Type: TypeTitle, Content: "1 Experimental setup and procedure"},
		{Type: TypeTitle, Content: "References:"},
		{Type: TypeRefText, Content: "[1] ref"},
		{Type: TypeTitle, Content: "Effects of ultrasonics cleaning and laser conditioning on the laser induced damage threshold of the antireflection"},
	}
	got := Markdown(blocks)
	want := "# Effects of ultrasonic cleaning and laser conditioning on the antireflection coating threshold\n\n## 1 Experimental setup and procedure\n\n" +
		"## References:\n\n[1] ref\n\n" +
		"# Effects of ultrasonics cleaning and laser conditioning on the laser induced damage threshold of the antireflection"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMarkdownReferenceGroup(t *testing.T) {
	blocks := []Block{
		{Type: TypeTitle, Content: "# References"},
		{Type: TypeRefText, Content: "[1] first"},
		{Type: TypeRefText, Content: "[2] second  "},
		{Type: TypeRefText, Content: ""}, // empty entries are skipped but do not break the group
		{Type: TypeRefText, Content: "[3] third"},
		{Type: TypeText, Content: "after"},
	}
	// Upstream ReferenceGroup breaks entries with "   \n" (three-space hard break), not blank-line paragraphs.
	want := "# References\n\n[1] first   \n[2] second   \n[3] third\n\nafter"
	if got := Markdown(blocks); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMarkdownImagePlaceholder(t *testing.T) {
	blocks := []Block{
		{Type: TypeText, Content: "before"},
		{Type: TypeImage, ImageName: "abc.jpg"},
		{Type: TypeChart, ImageName: "def.jpg",
			Content: "<details>\n<summary>line</summary>\n\n| a | b |\n</details>"},
		{Type: TypeImage}, // no asset and no content: skip
	}
	want := "before\n\n![](images/abc.jpg)\n\n![](images/def.jpg)\n\n" +
		"<details>\n<summary>line</summary>\n\n| a | b |\n</details>"
	if got := Markdown(blocks); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMarkdownPageLocalHeadings(t *testing.T) {
	// Markdown is assembled page by page: a section heading that happens to be
	// the first heading on page 2 must stay level 2, not become a document title.
	blocks := []Block{
		{Type: TypeTitle, Content: "2 Results and discussion"},
		{Type: TypeTitle, Content: "2.1 Analysis of test results"},
	}
	got := MarkdownWithOptions(blocks, MarkdownOptions{PageIndex: 1})
	want := "## 2 Results and discussion\n\n## 2.1 Analysis of test results"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMarkdownOmitsChartDetailsWhenDisabled(t *testing.T) {
	blocks := []Block{
		{Type: TypeText, Content: "before"},
		{Type: TypeChart, ImageName: "def.jpg",
			Content: "<details>\n<summary>line</summary>\n\n| a | b |\n</details>\n\nFig. 1 caption"},
	}
	got := MarkdownWithOptions(blocks, MarkdownOptions{IncludeChartDetails: false})
	want := "before\n\n![](images/def.jpg)\n\nFig. 1 caption"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestPostProcessAbandonsPageFurniture(t *testing.T) {
	blocks := []Block{
		{Type: TypeHeader, Content: "C. Wang et al. / Optics & Laser Technology"},
		{Type: TypeText, Content: "body"},
		{Type: TypePageNumber, Content: "571"},
		{Type: TypeFooter, Content: "footer"},
		{Type: TypeAsideText, Content: "doi:10.1016/j.optlastec"},
		{Type: TypeFootnote, Content: "* Corresponding author"},
		{Type: TypePageFootnote, Content: "page note"},
		{Type: TypeRefText, Content: "[1] ref"},
	}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 2 {
		t.Fatalf("blocks = %d, want 2: %+v", len(got), got)
	}
	if got[0].Content != "body" || got[1].Type != TypeRefText {
		t.Errorf("kept = %+v", got)
	}
}

func TestPostProcessChartDetails(t *testing.T) {
	blocks := []Block{{Type: TypeImage, Content: "<|class_start|>chart<|class_end|>" +
		"<|sub_class_start|>line<|sub_class_end|>" +
		"<|content_start|>| x | y |\n| --- | --- |\n| 1 | 2 |<|content_end|>"}}
	got := PostProcess(blocks, DefaultPostOptions())
	if len(got) != 1 || got[0].Type != TypeChart || got[0].SubType != "line" {
		t.Fatalf("blocks = %+v", got)
	}
	want := "<details>\n<summary>line</summary>\n\n| x | y |\n| --- | --- |\n| 1 | 2 |\n</details>"
	if got[0].Content != want {
		t.Errorf("content = %q\nwant %q", got[0].Content, want)
	}
}

func TestPostProcessChartSubTypeNormalized(t *testing.T) {
	cases := map[string]string{
		"line chart":   "line",
		"Bar Chart":    "bar",
		"scatterplot":  "scatter",
		"scatter plot": "scatter",
		"line_plot":    "line",
		"heatmap":      "heatmap",
	}
	for in, want := range cases {
		blocks := []Block{{Type: TypeImage, Content: "<|class_start|>chart<|class_end|>" +
			"<|sub_class_start|>" + in + "<|sub_class_end|>" +
			"<|content_start|>| x |<|content_end|>"}}
		got := PostProcess(blocks, DefaultPostOptions())
		if len(got) != 1 {
			t.Fatalf("%q: blocks = %+v", in, got)
		}
		if wantSummary := "<summary>" + want + "</summary>"; !strings.Contains(got[0].Content, wantSummary) {
			t.Errorf("%q: content = %q, want %q", in, got[0].Content, wantSummary)
		}
	}
}

func TestPostProcessCollapsesExtraSpaces(t *testing.T) {
	blocks := []Block{
		{Type: TypeText, Content: "properties of  $HfO_{2}$  single layer"},
		{Type: TypeTitle, Content: "A  spaced  title"},
		{Type: TypeTable, Content: "<table><tr><td>a  b</td></tr></table>"},
		{Type: TypeRefText, Content: "[1]  Alvisi  $HfO_{2}$  films"},
	}
	got := PostProcess(blocks, DefaultPostOptions())
	if want := "properties of $HfO_{2}$ single layer"; got[0].Content != want {
		t.Errorf("text = %q, want %q", got[0].Content, want)
	}
	if want := "A spaced title"; got[1].Content != want {
		t.Errorf("title = %q, want %q", got[1].Content, want)
	}
	if want := "<table><tr><td>a  b</td></tr></table>"; got[2].Content != want {
		t.Errorf("table must keep alignment: %q", got[2].Content)
	}
	if want := "[1] Alvisi $HfO_{2}$ films"; got[3].Content != want {
		t.Errorf("ref_text = %q, want %q", got[3].Content, want)
	}
}

func TestPostProcessLatexDelimiters(t *testing.T) {
	blocks := []Block{
		{Type: TypeText, Content: `about \( 500\mathrm{nm} \) and \[ x = y \] end`},
		{Type: TypeEquation, Content: `E=mc^2`},
		{Type: TypeCode, Content: `print("\(x\)")`},
	}
	got := PostProcess(blocks, DefaultPostOptions())
	if want := `about $500\mathrm{nm}$ and $x = y$ end`; got[0].Content != want {
		t.Errorf("text = %q\nwant %q", got[0].Content, want)
	}
	if want := "$$\nE=mc^2\n$$"; got[1].Content != want {
		t.Errorf("equation = %q\nwant %q", got[1].Content, want)
	}
	if want := `print("\(x\)")`; got[2].Content != want {
		t.Errorf("code = %q\nwant %q (code must not be rewritten)", got[2].Content, want)
	}
	if strings.Contains(got[0].Content, `\(`) {
		t.Errorf("inline delimiters not normalized: %q", got[0].Content)
	}
}
