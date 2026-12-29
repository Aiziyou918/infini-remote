//go:build windows

package gui

import (
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

func (b *windowsBackend) openBrowserURL(value string, checkLease func() error) error {
	link, err := windows.UTF16PtrFromString(value)
	if err != nil {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "invalid HTTP(S) URL", "", nil)
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if err := b.foregroundPermission(fg); err != nil {
		return err
	}
	_, guard := b.inputLeaseGuard(checkLease)
	if err := guard(); err != nil {
		return err
	}
	// Pass one validated URL as lpFile. No executable, arguments or command
	// interpreter, and no keyboard input into a potentially unrelated window.
	verb, _ := windows.UTF16PtrFromString("open")
	if err := windows.ShellExecute(0, verb, link, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return protocol.OutcomeUnknownError("Windows did not confirm default browser navigation", nil)
	}
	return partialGUIError(waitWhileLeased(guard, 150*time.Millisecond), "browser navigation was requested before interruption",
		map[string]any{"navigation_requested": true})
}
