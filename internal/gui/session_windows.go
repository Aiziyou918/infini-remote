//go:build windows

package gui

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// The parent owns the local RDP control. Only it can identify its child via
// WTSGetChildSessionId. A worker must also independently reject the console.
type childLink struct {
	session    uint32
	parent     uint32
	conn       net.Conn
	live       atomic.Bool
	policy     byte
	idleSince  time.Time
	nextCheck  time.Time
	lastResult byte
	blocker    string
}

func (b *windowsBackend) desktopMode() string {
	if b.child != nil {
		return "child"
	}
	return "background"
}

func (c *childLink) active() bool {
	console := windows.WTSGetActiveConsoleSessionId()
	return c.live.Load() && console != 0 && console != ^uint32(0) && console != c.session
}

// The parent can remain active over RDP while the physical console is
// showing the sign-in screen. Bind to the verified pipe server's actual
// session rather than assuming the console owns InfiniSession.
func parentSession(conn net.Conn) (uint32, error) {
	fd, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, fmt.Errorf("cannot identify InfiniSession pipe server")
	}
	var pid, session uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &pid); err != nil {
		return 0, err
	}
	if err := windows.ProcessIdToSessionId(pid, &session); err != nil {
		return 0, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	exe, err := os.Executable()
	if err != nil || !strings.EqualFold(processImagePath(h), normalizeTaskbarPath(filepath.Join(filepath.Dir(exe), "InfiniSession.exe"))) {
		return 0, fmt.Errorf("InfiniSession must be the companion next to rwd")
	}
	return session, nil
}

func activeParent(parent, child uint32) bool {
	console := windows.WTSGetActiveConsoleSessionId()
	if console == 0 || console == ^uint32(0) || console == child || parent == 0 || parent == child {
		return false
	}
	if console == parent {
		return true
	}
	var list *windows.WTS_SESSION_INFO
	var count uint32
	if windows.WTSEnumerateSessions(0, 0, 1, &list, &count) != nil || list == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(list)))
	for _, s := range unsafe.Slice(list, count) {
		if s.SessionID == parent {
			return s.State == windows.WTSActive
		}
	}
	return false
}

func (c *childLink) heartbeat() error {
	var ids [2]uint32
	if err := c.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if err := binary.Read(c.conn, binary.LittleEndian, &ids); err != nil {
		return err
	}
	if ids[0] != c.parent || ids[1] != c.session || !activeParent(c.parent, c.session) {
		return fmt.Errorf("InfiniSession did not confirm this Windows child desktop")
	}
	var policy [1]byte
	if _, err := c.conn.Read(policy[:]); err != nil {
		return err
	}
	c.policy = policy[0]
	return nil
}

func (b *windowsBackend) ConnectChild(ctx context.Context, worker *Worker) (context.Context, error) {
	session, err := platform.CurrentWindowsSessionID()
	if err != nil {
		return nil, err
	}
	if session == 0 || session == windows.WTSGetActiveConsoleSessionId() {
		return nil, fmt.Errorf("start the child worker from inside InfiniSession, never on the console")
	}
	id, err := platform.CurrentUserIdentity()
	if err != nil {
		return nil, err
	}
	dial, done := context.WithTimeout(ctx, 3*time.Second)
	defer done()
	conn, err := platform.NewLocalIPC().Dial(dial, `\\.\pipe\infini-session-v2-`+id.UserID)
	if err != nil {
		return nil, fmt.Errorf("connect to InfiniSession: %w", err)
	}
	parent, err := parentSession(conn)
	if err != nil || session == parent {
		conn.Close()
		return nil, fmt.Errorf("InfiniSession must be running in a separate parent session")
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
		for lifetime.Err() == nil {
			result := link.releaseIfIdle(worker, time.Now())
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if _, err := conn.Write([]byte{result}); err != nil || link.heartbeat() != nil {
				return
			}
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
