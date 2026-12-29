//go:build darwin && cgo

package gui

import (
	"image"
	"image/color"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestMacAXBatchReads(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "ax-controls")
	build := exec.Command("clang", "-fobjc-arc", "-fblocks", "-mmacosx-version-min=14.0",
		"testdata/ax_controls.m", "-framework", "AppKit", "-framework", "ApplicationServices", "-o", exe)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build AX fixture: %v\n%s", err, output)
	}
	if output, err := exec.Command(exe).CombinedOutput(); err != nil {
		t.Fatalf("run AX fixture: %v\n%s", err, output)
	}
}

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

func TestMacNoticeTargetsObservedWindowAndActualInput(t *testing.T) {
	w := NewWorker(&mockNoticeBackend{}, nil)
	if _, err := w.useDesktop("", true); err != nil {
		t.Fatal(err)
	}
	defer w.shutdownUsage()
	n := w.notice
	bounds := protocol.Rect{X: -800, Y: 10, W: 500, H: 300}
	s := &StoredSnapshot{SessionEpoch: w.SessionEpoch(), Captured: &CapturedSnapshot{
		WindowHandle: 8, WindowProcessID: 18, macWindowBounds: &bounds,
	}}
	check := func(id, pid uint32) {
		t.Helper()
		v := n.view()
		if v.windowID != id || v.windowPID != pid {
			t.Fatalf("marked %d/%d, want %d/%d", v.windowID, v.windowPID, id, pid)
		}
	}
	n.observed(s)
	check(8, 18)
	s.Captured.WindowMinimized = true
	n.observed(s)
	check(0, 0)
	s = &StoredSnapshot{SessionEpoch: w.SessionEpoch(), Captured: &CapturedSnapshot{
		ForegroundWindow: 9, WindowProcessID: 19, macWindowBounds: &bounds,
		macDesktopWindows: []macDesktopWindow{{id: 10, pid: 20, bounds: bounds}},
		ImageWidth:        800, ImageHeight: 600,
	}}
	n.observed(s)
	check(0, 0)
	s.observeParams.IncludeControls = true
	n.observed(s)
	check(9, 19)
	w.markActionWindow(s, -700, 20, true)
	check(10, 20)
	x, y := 100, 20
	n.action(s, protocol.GUIActParams{Action: "click", X: &x, Y: &y})
	n.observed(s)
	check(10, 20)
	w.markActionWindow(s, 0, 0, false)
	check(9, 19)
	w.markActionWindow(s, 600, 200, true)
	check(0, 0)
	w.markActionWindow(s, -700, 20, true)
	n.toggleHold("paused")
	check(0, 0)
	n.toggleHold("paused")
	w.markActionWindow(s, -700, 20, true)
	check(0, 0)
}
