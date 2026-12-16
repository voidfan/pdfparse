package mineru

import "testing"

func TestConvertOTSLSimpleTable(t *testing.T) {
	got := ConvertOTSLToHTML("<fcel>Header1<fcel>Header2<nl><fcel>a<fcel>b<nl>")
	want := "<table><tr><td>Header1</td><td>Header2</td></tr><tr><td>a</td><td>b</td></tr></table>"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestConvertOTSLEmptyCell(t *testing.T) {
	got := ConvertOTSLToHTML("<fcel>A<ecel><nl><fcel>1<fcel>2<nl>")
	want := "<table><tr><td>A</td><td></td></tr><tr><td>1</td><td>2</td></tr></table>"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestConvertOTSLSpans(t *testing.T) {
	got := ConvertOTSLToHTML("<fcel>A<lcel><nl><fcel>B<fcel>C<nl>")
	want := `<table><tr><td colspan="2">A</td></tr>` +
		"<tr><td>B</td><td>C</td></tr></table>"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestConvertOTSLEscapesHTML(t *testing.T) {
	got := ConvertOTSLToHTML("<fcel>a < b & c<nl>")
	want := "<table><tr><td>a &lt; b &amp; c</td></tr></table>"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestConvertOTSLPassthroughHTML(t *testing.T) {
	in := "<table><tr><td>x</td></tr></table>"
	if got := ConvertOTSLToHTML(in); got != in {
		t.Errorf("got %s, want passthrough", got)
	}
}
