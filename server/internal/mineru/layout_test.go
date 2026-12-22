package mineru

import (
	"testing"
)

func TestParseLayoutBasic(t *testing.T) {
	out := "<|box_start|>50 50 500 100<|box_end|><|ref_start|>title<|ref_end|>" +
		"<|box_start|>50 120 500 200<|box_end|><|ref_start|>text<|ref_end|>txt_contd_tgt" +
		"<|box_start|>600 100 900 300<|box_end|><|ref_start|>Table<|ref_end|><|rotate_left|>" +
		"<|box_start|>50 400 500 500<|box_end|><|ref_start|>inline_formula<|ref_end|>"

	blocks, warnings := ParseLayout(out, DefaultOptions())
	if len(warnings) != 0 {
		t.Errorf("warnings = %v", warnings)
	}
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d, want 3 (inline_formula skipped): %+v", len(blocks), blocks)
	}
	if blocks[0].Type != TypeTitle || blocks[0].BBox != [4]float64{0.05, 0.05, 0.5, 0.1} {
		t.Errorf("block0 = %+v", blocks[0])
	}
	if !blocks[1].MergePrev {
		t.Error("text block should have MergePrev=true")
	}
	if blocks[2].Type != TypeTable || blocks[2].Angle != 270 || !blocks[2].AngleSet {
		t.Errorf("block2 = %+v", blocks[2])
	}
}

func TestParseLayoutInvalidBBox(t *testing.T) {
	out := "<|box_start|>100 100 1100 200<|box_end|><|ref_start|>text<|ref_end|>" +
		"<|box_start|>300 300 300 400<|box_end|><|ref_start|>text<|ref_end|>" +
		"<|box_start|>400 400 100 500<|box_end|><|ref_start|>text<|ref_end|>"
	blocks, warnings := ParseLayout(out, DefaultOptions())
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d, want 1: %+v", len(blocks), blocks)
	}
	// The reversed box (400,400)-(100,500) is swapped to (0.1..0.4, 0.4..0.5)
	if blocks[0].BBox != [4]float64{0.1, 0.4, 0.4, 0.5} {
		t.Errorf("bbox = %v", blocks[0].BBox)
	}
	if len(warnings) != 2 {
		t.Errorf("warnings = %v, want 2", warnings)
	}
}

func TestParseLayoutNoMatch(t *testing.T) {
	blocks, warnings := ParseLayout("just some markdown", DefaultOptions())
	if len(blocks) != 0 {
		t.Errorf("blocks = %v", blocks)
	}
	if len(warnings) != 1 {
		t.Errorf("warnings = %v, want 1", warnings)
	}
}

func TestParseLayoutDedup(t *testing.T) {
	out := "<|box_start|>100 100 500 300<|box_end|><|ref_start|>text<|ref_end|>" +
		"<|box_start|>101 101 500 300<|box_end|><|ref_start|>text<|ref_end|>" +
		"<|box_start|>100 100 500 300<|box_end|><|ref_start|>title<|ref_end|>"
	blocks, _ := ParseLayout(out, DefaultOptions())
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2 (same type deduped, different type kept): %+v", len(blocks), blocks)
	}
}

func TestParseLayoutFiltersTableInternalBlocks(t *testing.T) {
	out := "<|box_start|>100 100 900 800<|box_end|><|ref_start|>table<|ref_end|>" +
		"<|box_start|>200 200 400 300<|box_end|><|ref_start|>text<|ref_end|>" +
		"<|box_start|>200 400 400 500<|box_end|><|ref_start|>equation<|ref_end|>" +
		"<|box_start|>200 900 400 950<|box_end|><|ref_start|>text<|ref_end|>"
	blocks, _ := ParseLayout(out, DefaultOptions())
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2 (table + outside text): %+v", len(blocks), blocks)
	}
	if blocks[0].Type != TypeTable {
		t.Errorf("block0 = %+v", blocks[0])
	}
	if blocks[1].BBox[1] != 0.9 {
		t.Errorf("outside text bbox = %v", blocks[1].BBox)
	}
}
