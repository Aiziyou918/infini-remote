//go:build darwin && cgo

package gui

import (
	"image"
	"image/color"
	"testing"
)

func TestMacInputPointRejectsChangedPixels(t *testing.T) {
	before := image.NewRGBA(image.Rect(0, 0, 26, 26))
	after := image.NewRGBA(before.Bounds())
	for y := 0; y < 12; y++ {
		for x := 0; x < 12; x++ {
			after.SetRGBA(x, y, color.RGBA{R: 180, G: 120, B: 60, A: 255})
		}
	}
	if macPointUnchanged(before, after, 6, 6) {
		t.Fatal("physical input would be allowed on a region that changed")
	}
	if !macPointUnchanged(before, after, 20, 20) {
		t.Fatal("changes away from the target point should not invalidate it")
	}
}

func TestMacKeyChord(t *testing.T) {
	plain, plainFlags, err := macKeyChord("A")
	if err != nil || plain != 0 || plainFlags != 0 {
		t.Fatalf("ANSI A must be recognized even though its key code is zero: %d, %d, %v", plain, plainFlags, err)
	}
	command, commandFlags, err := macKeyChord("Command+Shift+A")
	if err != nil || command != plain || commandFlags == 0 {
		t.Fatalf("could not parse a macOS shortcut: %d, %d, %v", command, commandFlags, err)
	}
	for _, invalid := range []string{"Ctrl+Shift", "A+B", "Command+"} {
		if _, _, err := macKeyChord(invalid); err == nil {
			t.Fatalf("accepted invalid key chord %q", invalid)
		}
	}
}

func TestMacScrollLines(t *testing.T) {
	for _, tc := range []struct{ delta, lines int }{
		{0, -3}, {-120, -3}, {120, 3}, {-240, -6}, {1, 1}, {-1, -1}, {20000, 250}, {-20000, -250},
	} {
		if got := macScrollLines(tc.delta); got != tc.lines {
			t.Errorf("macScrollLines(%d) = %d, want %d", tc.delta, got, tc.lines)
		}
	}
}
