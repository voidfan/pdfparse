// Package prompt defines MinerU2.5's official task prompts and Qwen2-VL chat template
// assembly.
//
// The prompts match the MinerU upstream verbatim (opendatalab/mineru-vl-utils,
// MinerUClient.DEFAULT_PROMPTS): each task string begins with a newline, immediately after
// <|vision_end|>. Layout detection outputs a token stream (<|box_start|>…), while the other
// tasks output markdown / OTSL / LaTeX.
package prompt

import "fmt"

// Qwen2-VL special tokens.
const (
	ImStart     = "<|im_start|>"
	ImEnd       = "<|im_end|>"
	VisionStart = "<|vision_start|>"
	VisionEnd   = "<|vision_end|>"
	ImagePad    = "<|image_pad|>"
)

// DefaultImagePad is the single-image placeholder token; BuildQwen2VLChat wraps it as
// <|vision_start|>…<|vision_end|>, and the mtmd backend then expands it into n tokens
// according to the vision encoding result.
const DefaultImagePad = ImagePad

// Task represents the task type of a single VLM inference.
type Task int

const (
	TextRecognition Task = iota + 1
	LayoutDetection
	TableRecognition
	FormulaRecognition
	ImageAnalysis
)

// String returns the official MinerU prompt text (with a leading newline, matching
// upstream); an unknown task returns an empty string.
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

// Valid reports whether t is a known task.
func (t Task) Valid() bool { return t.String() != "" }

// BuildQwen2VLChat assembles a single-image inference prompt using the Qwen2-VL chat
// template. imagePad is the vision placeholder token (usually DefaultImagePad); the function
// wraps it as <|vision_start|>…<|vision_end|>, and llama.cpp mtmd expands <|image_pad|> into
// n tokens according to the vision encoding result.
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
