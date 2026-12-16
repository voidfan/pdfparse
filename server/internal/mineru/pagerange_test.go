package mineru

import (
	"reflect"
	"testing"
)

func TestNormalizePageRangeOpenEnded(t *testing.T) {
	got, err := NormalizePageRange(" 5- ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "5-" {
		t.Fatalf("got %q, want %q", got, "5-")
	}
	if _, err := NormalizePageRange("-5"); err == nil {
		t.Fatal("open start should be rejected")
	}
	if _, err := NormalizePageRange("r3-"); err == nil {
		t.Fatal("reversed open-ended range should be rejected")
	}
}

func TestParsePageRangeOpenEnded(t *testing.T) {
	got, err := ParsePageRange("5-", 8)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{4, 5, 6, 7}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := ParsePageRange("5-", 3); err == nil {
		t.Fatal("start beyond page count should be out of bounds")
	}
}

func TestParsePageRangeBasics(t *testing.T) {
	got, err := ParsePageRange("2-4,7", 8)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 2, 3, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := ParsePageRange("1-9", 8); err == nil {
		t.Fatal("end beyond page count should error")
	}
}

func TestCountPageRangeOpenEnded(t *testing.T) {
	if n := CountPageRange("5-"); n != -1 {
		t.Fatalf("CountPageRange(5-) = %d, want -1", n)
	}
	if n := CountPageRange("1-3,5"); n != 4 {
		t.Fatalf("CountPageRange(1-3,5) = %d, want 4", n)
	}
}
