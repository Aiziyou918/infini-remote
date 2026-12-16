//go:build windows

package gui

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// The parent owns the local RDP control. Only it can identify its child via
// WTSGetChildSessionId. A worker must also independently reject the console.
type childLink struct {
	session uint32
	parent  uint32
	conn    net.Conn
	live    atomic.Bool
}

func (b *windowsBackend) desktopMode() string {
	if b.child != nil {
		return "child"
	}
	return "background"
}

func (c *childLink) active() bool {
	return c.live.Load() && windows.WTSGetActiveConsoleSessionId() == c.parent
}

func (c *childLink) heartbeat() error {
	var ids [2]uint32
	if err := c.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if err := binary.Read(c.conn, binary.LittleEndian, &ids); err != nil {
		return err
	}
	if ids[0] != c.parent || ids[1] != c.session || c.parent != windows.WTSGetActiveConsoleSessionId() {
		return fmt.Errorf("InfiniSession did not confirm this Windows child desktop")
	}
	return nil
}

func (b *windowsBackend) ConnectChild(ctx context.Context) (context.Context, error) {
	session, err := platform.CurrentWindowsSessionID()
	if err != nil {
		return nil, err
	}
	parent := windows.WTSGetActiveConsoleSessionId()
	if session == 0 || parent == 0 || parent == ^uint32(0) || session == parent {
		return nil, fmt.Errorf("start the child worker from inside InfiniSession, never on the console")
	}
	id, err := platform.CurrentUserIdentity()
	if err != nil {
		return nil, err
	}
	dial, done := context.WithTimeout(ctx, 3*time.Second)
	defer done()
	conn, err := platform.NewLocalIPC().Dial(dial, `\\.\pipe\infini-session-`+id.UserID)
	if err != nil {
		return nil, fmt.Errorf("connect to InfiniSession: %w", err)
	}
	link := &childLink{session: session, parent: parent, conn: conn}
	if err := link.heartbeat(); err != nil {
		conn.Close()
		return nil, err
	}
	link.live.Store(true)
	b.child = link
	lifetime, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		defer conn.Close()
		defer link.live.Store(false)
		for lifetime.Err() == nil && link.heartbeat() == nil {
		}
	}()
	return lifetime, nil
}

// No Invoke, SetFocus, window activation, Win32 messages or injected input.
// Run only the UIA Value pattern and recheck the target right before SetValue.
func (b *windowsBackend) SetBackgroundValue(snap *StoredSnapshot, p protocol.GUIActParams, checkUse func() error) error {
	target := snap.Captured.WindowHandle
	if target == 0 || snap.Captured.WindowProcessID == 0 || strings.HasPrefix(getClassName(target), "Chrome_WidgetWin") {
		return controlUnavailable("observe a named background application window; use the browser tool for Chrome")
	}
	var control *StoredControl
	for i := range snap.Captured.Controls {
		item := &snap.Captured.Controls[i]
		if item.Public.Ref == p.ControlRef && len(item.uiaID) > 0 {
			control = item
			break
		}
	}
	if control == nil || control.Public.ValueTruncated {
		return controlUnavailable("an editable UI Automation control from this window is required")
	}
	guard := func() error {
		if ok, reason := b.Available(); !ok {
			return controlUnavailable(reason)
		}
		if err := b.ValidateSnapshotStillValid(snap); err != nil {
			return err
		}
		if err := b.checkUIPI(target); err != nil {
			return err
		}
		foreground, _, _ := procGetForegroundWindow.Call()
		if foreground == 0 || windowsProcessID(foreground) == 0 || windowRelatedTo(foreground, target) ||
			windowRelatedTo(target, foreground) || rootWindow(foreground) == rootWindow(target) {
			return controlUnavailable("the target application is in use; refusing to edit the foreground")
		}
		return checkUse()
	}
	if err := guard(); err != nil {
		return err
	}
	_, err := actAutomationControl(snap, control, p, guard, &control.Public.Value)
	return err
}
