//go:build windows

package gui

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/png"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Only sends window messages to the test panel. No desktop capture,
// synthetic system input or changes to the user's saved preferences.
func TestWindowsLocalNotice(t *testing.T) {
	if os.Getenv("RW_NOTICE_TEST") != "1" {
		t.Skip("opt in to a visible native panel with RW_NOTICE_TEST=1")
	}
	var frame bytes.Buffer
	sample := image.NewRGBA(image.Rect(0, 0, 640, 360))
	if file := os.Getenv("RW_NOTICE_FIXTURE"); file != "" {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		anim, err := gif.DecodeAll(f)
		if err != nil {
			t.Fatal(err)
		}
		sample = image.NewRGBA(image.Rect(0, 0, anim.Config.Width, anim.Config.Height))
		for _, frame := range anim.Image {
			draw.Draw(sample, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
		}
	}
	if err := png.Encode(&frame, sample); err != nil {
		t.Fatal(err)
	}
	_ = NewPlatformBackend()
	foreground, _, _ := procGetForegroundWindow.Call()
	ended := make(chan struct{}, 1)
	n := newNotice(func() { ended <- struct{}{} })
	defer n.close()
	thread := &desktopOverlayThread{stopped: make(chan struct{}), commands: make(chan func(), 1)}
	ready := make(chan error, 1)
	go thread.run(n, "", ready)
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	defer func() { procPostThreadMessageW.Call(uintptr(thread.tid), wmQuit, 0, 0); <-thread.stopped }()
	done := make(chan struct{})
	thread.commands <- func() {
		defer close(done)
		b := thread.overlay.card
		click := func(i int, mode string) {
			r := b.button(i)
			p := uintptr((r.Left+r.Right)/2) | uintptr((r.Top+r.Bottom)/2)<<16
			if res, _, _ := procSendMessageW.Call(b.hwnd, 0x0021, 0, 1); res != 3 {
				t.Error("window accepts activation")
			}
			procSendMessageW.Call(b.hwnd, 0x0201, 1, p)
			procSendMessageW.Call(b.hwnd, 0x0202, 0, p)
			if i != 4 && n.view().mode() != mode {
				t.Errorf("button %d: got %s, expected %s", i, n.view().mode(), mode)
			}
			if got, _, _ := procGetForegroundWindow.Call(); got == b.hwnd {
				t.Error("notice took keyboard focus")
			}
		}
		click(1, "watch")
		snap := &StoredSnapshot{Captured: &CapturedSnapshot{ImageBytes: frame.Bytes(), ImageWidth: sample.Rect.Dx(), ImageHeight: sample.Rect.Dy()}}
		n.observed(snap)
		x, y := sample.Rect.Dx()/2, sample.Rect.Dy()/2
		n.action(snap, protocol.GUIActParams{Action: "set_text", X: &x, Y: &y})
		thread.overlay.refresh(true)
		if b.pixels == nil || !b.marked {
			t.Error("missing preview or marker")
		}
		b.pressed, b.mouse, b.origin = "move", winPoint{}, b.pos
		b.drag(winPoint{16, 20})
		if b.pos == b.origin {
			t.Error("drag failed")
		}
		b.release()
		b.pressed, b.startWidth = "resize", b.previewWidth
		b.drag(winPoint{96, 0})
		if b.previewWidth != b.startWidth+96 {
			t.Error("resize failed")
		}
		b.release()
		if path := os.Getenv("RW_NOTICE_OUTPUT"); path != "" {
			if err := saveTestNotice(b, path); err != nil {
				t.Error(err)
			}
		}
		click(2, "paused")
		if b.pixels != nil {
			t.Error("paused panel retained image")
		}
		click(2, "watch")
		click(3, "takeover")
		click(3, "watch")
		click(0, "silent")
		click(4, "")
	}
	if ok, _, err := procPostThreadMessageW.Call(uintptr(thread.tid), wmOverlayCommand, 0, 0); ok == 0 {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("notice message thread stalled")
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("end did not fire")
	}
	after, _, _ := procGetForegroundWindow.Call()
	t.Logf("foreground unchanged: %t", after == foreground)
}

// Render the panel alone to an offscreen bitmap, including the supplied fixture.
func saveTestNotice(b *noticeCard, path string) error {
	screen, _, _ := procGetDC.Call(b.hwnd)
	defer procReleaseDC.Call(b.hwnd, screen)
	dc, _, _ := procCreateCompatibleDC.Call(screen)
	defer procDeleteDC.Call(dc)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(screen, uintptr(b.w), uintptr(b.h))
	defer procDeleteObject.Call(bitmap)
	old, _, _ := procSelectObject.Call(dc, bitmap)
	b.paint(dc)
	procSelectObject.Call(dc, old)
	info := bitmapInfo{BmiHeader: bitmapInfoHeader{BiSize: uint32(unsafe.Sizeof(bitmapInfoHeader{})), BiWidth: b.w, BiHeight: -b.h, BiPlanes: 1, BiBitCount: 32}}
	out := image.NewRGBA(image.Rect(0, 0, int(b.w), int(b.h)))
	if lines, _, err := procGetDIBits.Call(dc, bitmap, 0, uintptr(b.h), uintptr(unsafe.Pointer(&out.Pix[0])), uintptr(unsafe.Pointer(&info)), dibRGBColors); lines == 0 {
		return fmt.Errorf("render panel: %w", err)
	}
	for i := 0; i < len(out.Pix); i += 4 {
		out.Pix[i], out.Pix[i+2], out.Pix[i+3] = out.Pix[i+2], out.Pix[i], 255
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, out)
}
