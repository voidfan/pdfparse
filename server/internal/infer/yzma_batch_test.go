//go:build llamacpp

package infer

import "testing"

func TestBlameKV(t *testing.T) {
	const perSeq = 3968 // ctx 16384 / 4 slots - 512 reserve

	tests := []struct {
		name       string
		pos        []int
		wantIdx    int
		wantOK     bool
		wantNear   bool
		wantOutlie bool
	}{
		{
			name:       "longest output near budget is blamed",
			pos:        []int{235, 3154, 80},
			wantIdx:    1,
			wantOK:     true,
			wantNear:   true, // 3154 >= 3/4 * 3968 = 2976
			wantOutlie: true, // 3154 >= 2*235+64
		},
		{
			name:       "outlier below budget is still blamed",
			pos:        []int{120, 900, 150},
			wantIdx:    1,
			wantOK:     true,
			wantNear:   false,
			wantOutlie: true, // 900 >= 2*150+64
		},
		{
			name:    "evenly loaded sequences: no blame, clear the cache",
			pos:     []int{1500, 1600, 1400},
			wantOK:  false,
			wantIdx: 1, // largest, but the judgement is inconclusive
		},
		{
			name:     "single sequence: only near-budget counts",
			pos:      []int{400},
			wantOK:   false,
			wantIdx:  0,
			wantNear: false,
		},
		{
			name:     "single sequence near budget: blame",
			pos:      []int{3100},
			wantOK:   true,
			wantIdx:  0,
			wantNear: true,
		},
		{
			name:   "empty candidates",
			pos:    nil,
			wantOK: false,
		},
		{
			name:       "tie picks the first, still inconclusive",
			pos:        []int{800, 800},
			wantIdx:    0,
			wantOK:     false,
			wantOutlie: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idx, near, outlier, ok := blameKV(tc.pos, perSeq)
			if idx != tc.wantIdx {
				t.Errorf("blameKV(%v) idx = %d, want %d", tc.pos, idx, tc.wantIdx)
			}
			if ok != tc.wantOK {
				t.Errorf("blameKV(%v) ok = %v, want %v (near=%v outlier=%v)",
					tc.pos, ok, tc.wantOK, near, outlier)
			}
			if near != tc.wantNear {
				t.Errorf("blameKV(%v) nearBudget = %v, want %v", tc.pos, near, tc.wantNear)
			}
			if outlier != tc.wantOutlie {
				t.Errorf("blameKV(%v) outlier = %v, want %v", tc.pos, outlier, tc.wantOutlie)
			}
		})
	}
}

func TestBlameKVTieOrder(t *testing.T) {
	// On a tie, pick the earlier slot: which one is isolated does not affect correctness, but the behavior should be predictable.
	idx, _, _, _ := blameKV([]int{10, 3200, 3200}, 3968)
	if idx != 1 {
		t.Errorf("blameKV tie idx = %d, want 1 (first of the tied maxima)", idx)
	}
}

func TestGenBudget(t *testing.T) {
	tests := []struct {
		name                     string
		perSeq, promptCells, max int
		want                     int
	}{
		{
			// Arithmetic from a production log: per_seq=4096, an image occupies 797 KV
			// cells (mtmd reports only 52 positions), so the real generation budget is
			// 3299 — the old algorithm gave 4044, and every long output therefore
			// inevitably hit rc=1 near 4096.
			name:   "image cells, not positions, bound the output",
			perSeq: 4096, promptCells: 797, max: 8192, want: 3299,
		},
		{name: "max_tokens caps the budget", perSeq: 4096, promptCells: 100, max: 2048, want: 2048},
		{name: "max_tokens 0 means ctx only", perSeq: 4096, promptCells: 100, max: 0, want: 3996},
		{name: "exact fit leaves nothing", perSeq: 4096, promptCells: 4096, max: 8192, want: 0},
		{name: "over budget clamps to zero", perSeq: 4096, promptCells: 5000, max: 8192, want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := genBudget(tc.perSeq, tc.promptCells, tc.max); got != tc.want {
				t.Errorf("genBudget(%d, %d, %d) = %d, want %d",
					tc.perSeq, tc.promptCells, tc.max, got, tc.want)
			}
		})
	}
}

func TestSecondPos(t *testing.T) {
	for _, tc := range []struct {
		pos  []int
		want int
	}{
		{nil, 0},
		{[]int{7}, 0},
		{[]int{235, 3154, 80}, 235},
		{[]int{5, 5}, 5},
	} {
		if got := secondPos(tc.pos); got != tc.want {
			t.Errorf("secondPos(%v) = %d, want %d", tc.pos, got, tc.want)
		}
	}
}
