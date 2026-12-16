// Package prompt 定义 MinerU2.5 的官方任务提示词与 Qwen2-VL chat 模板拼接。
//
// 提示词逐字对齐 MinerU 上游（opendatalab/mineru-vl-utils，
// MinerUClient.DEFAULT_PROMPTS）：每个任务串都以换行开头，紧跟在
// <|vision_end|> 之后。布局检测输出记号流（<|box_start|>…），
// 其余任务输出 markdown / OTSL / LaTeX。
package prompt

import "fmt"

// Qwen2-VL 特殊 token。
const (
	ImStart     = "<|im_start|>"
	ImEnd       = "<|im_end|>"
	VisionStart = "<|vision_start|>"
	VisionEnd   = "<|vision_end|>"
	ImagePad    = "<|image_pad|>"
)

// DefaultImagePad 是单图占位 token；BuildQwen2VLChat 会将其包裹为
// <|vision_start|>…<|vision_end|>，mtmd 后端再按视觉编码结果展开为 n 个。
const DefaultImagePad = ImagePad

// Task 表示一次 VLM 推理的任务类型。
type Task int

const (
	TextRecognition Task = iota + 1
	LayoutDetection
	TableRecognition
	FormulaRecognition
	ImageAnalysis
)

// String 返回 MinerU 官方 prompt 文本（含前导换行，与上游一致）；
// 未知任务返回空串。
func (t Task) String() string {
	switch t {
	case TextRecognition:
		return "\nText Recognition:"
	case LayoutDetection:
		return "\nLayout Detection:"
	case TableRecognition:
		return "\nTable Recognition:"
	case FormulaRecognition:
		return "\nFormula Recognition:"
	case ImageAnalysis:
		return "\nImage Analysis:"
	default:
		return ""
	}
}

// Valid 报告 t 是否为已知任务。
func (t Task) Valid() bool { return t.String() != "" }

// BuildQwen2VLChat 按 Qwen2-VL chat 模板拼接单图推理 prompt。
// imagePad 是视觉占位 token（通常传 DefaultImagePad），函数负责包裹
// <|vision_start|>…<|vision_end|>；llama.cpp mtmd 会把 <|image_pad|>
// 按视觉编码结果展开为 n 个。
func BuildQwen2VLChat(imagePad string, t Task) (string, error) {
	if !t.Valid() {
		return "", fmt.Errorf("prompt: unknown task %d", int(t))
	}
	return ImStart + "user\n" +
		VisionStart + imagePad + VisionEnd +
		t.String() +
		ImEnd + "\n" +
		ImStart + "assistant\n", nil
}
