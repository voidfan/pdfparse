package prompt

import (
	"strings"
	"testing"
)

func TestTaskString(t *testing.T) {
	cases := map[Task]string{
		TextRecognition:    "\nText Recognition:",
		LayoutDetection:    "\nLayout Detection:",
		TableRecognition:   "\nTable Recognition:",
		FormulaRecognition: "\nFormula Recognition:",
		ImageAnalysis:      "\nImage Analysis:",
	}
	for task, want := range cases {
		if got := task.String(); got != want {
			t.Errorf("Task(%d).String() = %q, want %q", task, got, want)
		}
	}
}

func TestUnknownTaskString(t *testing.T) {
	if got := Task(99).String(); got != "" {
		t.Errorf("Task(99).String() = %q, want empty", got)
	}
	if Task(99).Valid() {
		t.Error("Task(99).Valid() = true, want false")
	}
	if !TextRecognition.Valid() {
		t.Error("TextRecognition.Valid() = false, want true")
	}
}

func TestBuildQwen2VLChat(t *testing.T) {
	got, err := BuildQwen2VLChat("<|image_pad|>", TextRecognition)
	if err != nil {
		t.Fatalf("BuildQwen2VLChat() error = %v", err)
	}
	want := "<|im_start|>user\n" +
		"<|vision_start|><|image_pad|><|vision_end|>" +
		"\nText Recognition:" +
		"<|im_end|>\n" +
		"<|im_start|>assistant\n"
	if got != want {
		t.Errorf("BuildQwen2VLChat() =\n%q\nwant\n%q", got, want)
	}
}

func TestBuildQwen2VLChatInvalidTask(t *testing.T) {
	_, err := BuildQwen2VLChat("<|image_pad|>", Task(99))
	if err == nil {
		t.Fatal("BuildQwen2VLChat(Task(99)) should error")
	}
}

func TestBuildQwen2VLChatAllTasksContainMarkers(t *testing.T) {
	for _, task := range []Task{TextRecognition, LayoutDetection, TableRecognition, FormulaRecognition, ImageAnalysis} {
		got, err := BuildQwen2VLChat("<|image_pad|>", task)
		if err != nil {
			t.Fatalf("task %v: %v", task, err)
		}
		for _, marker := range []string{"<|vision_start|>", "<|vision_end|>", "<|im_start|>assistant", task.String()} {
			if !strings.Contains(got, marker) {
				t.Errorf("task %v prompt missing %q", task, marker)
			}
		}
	}
}
