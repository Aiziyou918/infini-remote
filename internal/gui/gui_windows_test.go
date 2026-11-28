//go:build windows

package gui

import (
	"bytes"
	"image/png"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestWindowsRealGUIBackendObserveAndLeaseMonitor(t *testing.T) {
	b := NewPlatformBackend()
	avail, reason := b.Available()
	if !avail {
		t.Skipf("interactive desktop unavailable: %s", reason)
	}

	// 1. Capture real downscaled Windows screenshot + foreground controls (read-only, zero input injection).
	snap, err := b.Observe(protocol.GUIObserveParams{
		IncludeControls: true,
		MaxWidth:        640,
		Format:          "png",
	})
	if err != nil {
		if avail, reason := b.Available(); !avail {
			t.Skipf("interactive desktop became unavailable: %s", reason)
		}
		t.Fatalf("real Windows Observe failed: %v", err)
	}
	if snap.ImageWidth <= 0 || snap.ImageWidth > 640 || snap.ImageHeight <= 0 {
		t.Fatalf("unexpected image dimensions: %dx%d", snap.ImageWidth, snap.ImageHeight)
	}
	if snap.DPIScale <= 0 {
		t.Fatalf("unexpected DPI scale: %f", snap.DPIScale)
	}
	img, err := png.Decode(bytes.NewReader(snap.ImageBytes))
	if err != nil {
		t.Fatalf("captured bytes are not valid PNG: %v", err)
	}
	if img.Bounds().Dx() != snap.ImageWidth || img.Bounds().Dy() != snap.ImageHeight {
		t.Fatalf("decoded PNG size %v != reported %dx%d", img.Bounds(), snap.ImageWidth, snap.ImageHeight)
	}

	// 2. Verify WH_MOUSE_LL + WH_KEYBOARD_LL + topmost overlay banner start and tear down cleanly.
	if err := b.StartLeaseMonitor(func(reason string) {}, "Infini Remote test lease monitor"); err != nil {
		t.Fatalf("StartLeaseMonitor failed: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	b.StopLeaseMonitor()
}
