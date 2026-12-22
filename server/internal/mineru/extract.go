package mineru

import "mineru/server/internal/prompt"

// CropTask represents a layout block that must be cropped for separate recognition.
type CropTask struct {
	Index int         // Index into the blocks returned by PrepareExtract
	Task  prompt.Task // MinerU prompt used for this block
}

// PrepareExtract reproduces the block selection logic of MinerUClient.prepare_for_extract:
//
//   - drop image_caption covered by image/chart/image_block (the caption is output with image analysis)
//   - list / equation_block / image_block are not cropped for recognition
//   - image/chart are not recognized by default; with image_analysis on, only standalone and large enough images are recognized
//   - remaining blocks choose Table/Formula/Text Recognition prompts by type
//
// Returns the filtered block list (order preserved) and crop recognition tasks.
func PrepareExtract(blocks []Block, opts Options) ([]Block, []CropTask) {
	opts = opts.withDefaults()
	threshold := opts.InternalBlockThreshold

	// Only drop captions when the owning visual is actually analyzed: its output
	// carries the caption. If image analysis is disabled (or only charts are
	// analyzed), keep the caption as a normal text block so it is not lost.
	captionContainers := map[string]struct{}{}
	if opts.ImageAnalysis {
		captionContainers[TypeChart] = struct{}{}
		if opts.ImageAnalysisImages {
			captionContainers[TypeImage] = struct{}{}
		}
	}
	internalCaptions := coveredIndices(blocks,
		map[string]struct{}{TypeImageCaption: {}},
		captionContainers,
		threshold)
	if len(internalCaptions) > 0 {
		kept := make([]Block, 0, len(blocks)-len(internalCaptions))
		for i, b := range blocks {
			if _, drop := internalCaptions[i]; !drop {
				kept = append(kept, b)
			}
		}
		blocks = kept
	}

	nonStandaloneVisual := coveredIndices(blocks,
		imageAnalysisTypes,
		map[string]struct{}{TypeImageBlock: {}},
		threshold)

	skip := map[string]struct{}{
		TypeList: {}, TypeEquationBlock: {}, TypeImageBlock: {},
	}
	if opts.SkipParatext {
		skip[TypeHeader] = struct{}{}
		skip[TypeFooter] = struct{}{}
		skip[TypePageNumber] = struct{}{}
		skip[TypeAsideText] = struct{}{}
		skip[TypePageFootnote] = struct{}{}
		skip[TypeFootnote] = struct{}{}
	}
	if !opts.ImageAnalysis {
		skip[TypeImage] = struct{}{}
		skip[TypeChart] = struct{}{}
	} else if !opts.ImageAnalysisImages {
		// Default: charts only. A generic photo/screenshot is often not
		// structured data and small VLMs can hallucinate text on it.
		skip[TypeImage] = struct{}{}
	}

	tasks := make([]CropTask, 0, len(blocks))
	for i, b := range blocks {
		if _, ok := skip[b.Type]; ok {
			continue
		}
		if _, visual := imageAnalysisTypes[b.Type]; visual {
			if _, nested := nonStandaloneVisual[i]; nested {
				continue
			}
			if !eligibleForImageAnalysis(b, opts) {
				continue
			}
		}
		tasks = append(tasks, CropTask{Index: i, Task: taskFor(b.Type)})
	}
	return blocks, tasks
}

func taskFor(typ string) prompt.Task {
	switch typ {
	case TypeTable:
		return prompt.TableRecognition
	case TypeEquation:
		return prompt.FormulaRecognition
	case TypeImage, TypeChart:
		return prompt.ImageAnalysis
	default:
		return prompt.TextRecognition
	}
}

func eligibleForImageAnalysis(b Block, opts Options) bool {
	w := b.BBox[2] - b.BBox[0]
	h := b.BBox[3] - b.BBox[1]
	return w > opts.ImageAnalysisMinBlockSize && h > opts.ImageAnalysisMinBlockSize ||
		w*h > opts.ImageAnalysisMinBlockArea
}
