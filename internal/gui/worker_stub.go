//go:build !windows

package gui

import (
	"fmt"
	"runtime"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type stubBackend struct{}

func NewPlatformBackend() Backend {
	return &stubBackend{}
}

func (s *stubBackend) Name() string { return runtime.GOOS + "_stub" }

func (s *stubBackend) Available() (bool, string) {
	return false, fmt.Sprintf("desktop GUI worker backend for %s is not yet enabled (Windows Win32 worker implemented first; Linux AT-SPI/Portal and macOS ScreenCaptureKit planned next)", runtime.GOOS)
}

func (s *stubBackend) Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
		State:  protocol.CapUnsupported,
		Reason: "desktop observation not implemented on " + runtime.GOOS,
	})
}

func (s *stubBackend) ValidateSnapshotStillValid(snap *StoredSnapshot) error { return nil }

func (s *stubBackend) ValidateControl(*StoredSnapshot, protocol.GUIActParams) error { return nil }

func (s *stubBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, _ func() error) (string, error) {
	return "", protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
		State:  protocol.CapUnsupported,
		Reason: "desktop control input not implemented on " + runtime.GOOS,
	})
}

func (s *stubBackend) ValidateInput(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
		State:  protocol.CapUnsupported,
		Reason: "desktop input not implemented on " + runtime.GOOS,
	})
}

func (s *stubBackend) ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams, _ *textInputProgress, _ func() error) error {
	return s.ValidateInput(snap, screenX, screenY, params)
}

func (s *stubBackend) WaitForIdle(checkUse func() error) error { return checkUse() }

func (s *stubBackend) StartUsage(func()) error { return nil }
func (s *stubBackend) StopUsage()              {}
func (s *stubBackend) OverlayVisible() bool    { return false }

func (s *stubBackend) StartLeaseMonitor(onHumanYield func(reason string), expiresAt time.Time) error {
	return fmt.Errorf("lease monitor unsupported on %s", runtime.GOOS)
}

func (s *stubBackend) StopLeaseMonitor() (string, bool) { return "", false }

func (s *stubBackend) Close() {}
