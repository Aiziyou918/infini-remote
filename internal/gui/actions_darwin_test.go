//go:build darwin && cgo

package gui

import (
	"image"
	"image/color"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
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

func TestMacDesktopInputSelectsWindowAtPoint(t *testing.T) {
	snapshot := &CapturedSnapshot{macDesktopWindows: []macDesktopWindow{
		{id: 11, pid: 21, bounds: protocol.Rect{X: -50, Y: 30, W: 90, H: 100}},
		{id: 12, pid: 22, title: "Background", bounds: protocol.Rect{X: 0, Y: 30, W: 90, H: 100}},
	}}
	for _, c := range []struct {
		x, y  int
		id    uint32
		title string
	}{{20, 50, 11, ""}, {40, 50, 12, "Background"}, {-10, 50, 11, ""}, {90, 50, 0, ""}} {
		target, title := macInputTarget(snapshot, c.x, c.y, true)
		if uint32(target.id) != c.id || title != c.title {
			t.Errorf("point (%d, %d) matched %d/%q, want %d/%q", c.x, c.y, target.id, title, c.id, c.title)
		}
	}
}
