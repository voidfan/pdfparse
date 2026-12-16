package mineru

import "mineru/server/internal/prompt"

// CropTask 表示一个需要裁剪出来单独识别的版面块。
type CropTask struct {
	Index int         // 在 PrepareExtract 返回的 blocks 中的下标
	Task  prompt.Task // 该块使用的 MinerU 提示词
}

// PrepareExtract 复现 MinerUClient.prepare_for_extract 的块筛选逻辑：
//
//   - 删除被 image/chart/image_block 覆盖的 image_caption（标题随图分析输出）
//   - list / equation_block / image_block 不裁剪识别
//   - image/chart 默认不识别；开启 image_analysis 后仅识别独立且足够大的图
//   - 其余块按类型选择 Table/Formula/Text Recognition 提示词
//
// 返回筛选后的块列表（顺序保持）与裁剪识别任务。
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
