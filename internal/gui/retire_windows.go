package gui

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/infini-remote/infini-remote/internal/platform"
	"golang.org/x/sys/windows"
)

// InfiniSession v2: K keeps the desktop, A allows automatic idle release,
// L asks for a safe local release, U expedites release on a UU conflict.
// B=busy, W=work remains, I=idle,
// S=sign-out requested, F=request failed. No logoff method is exposed to RPC.
const childIdleGrace = 2 * time.Minute

func (c *childLink) due(now time.Time, busy bool) bool {
	if busy || (c.policy != 'A' && c.policy != 'L' && c.policy != 'U') {
		c.idleSince = time.Time{}
		return false
	}
	if c.idleSince.IsZero() {
		c.idleSince = now
	}
	grace := childIdleGrace
	if c.policy == 'U' {
		grace = 10 * time.Second
	}
	return c.policy == 'L' || now.Sub(c.idleSince) >= grace
}

func (c *childLink) releaseIfIdle(w *Worker, now time.Time) byte {
	// Never stall the link while a capture, action or long wait is running.
	if !w.childGate.TryLock() {
		return 'B'
	}
	defer w.childGate.Unlock()
	defer func() { w.releaseState = c.blocker }()
	// A UU migration can happen before the first request even reaches
	// the worker. Give that request time to start and let active use finish.
	w.draining = c.policy == 'L'
	if w.retiring {
		if now.Before(c.nextCheck) {
			return 'S'
		}
		// An app may have vetoed sign-out. Do not repeatedly ask Windows.
		w.retiring = false
		c.lastResult = 'F'
	}
	w.mu.Lock()
	busy := w.usageID != "" || w.leaseActive || w.notice != nil
	w.mu.Unlock()
	if !c.due(now, busy) {
		c.blocker = ""
		if c.policy == 'K' {
			c.lastResult = 0
		}
		if busy {
			return 'B'
		}
		return 'I'
	}
	if c.lastResult == 'F' || now.Before(c.nextCheck) {
		return c.lastResult
	}
	c.lastResult = 'W'
	c.nextCheck = now.Add(5 * time.Second)
	tick, ok := desktopLastInput()
	c.blocker = "recent or unknown input"
	if !ok || desktopIdleSince(tick) < 15*time.Second {
		return 'W'
	}
	c.blocker = childBlocker(c.session)
	if c.blocker != "" {
		return 'W'
	}
	c.blocker = "session verification"
	// The peer confirms the current child every 250ms. ExitWindowsEx acts
	// only on the calling logon session, never a caller-supplied session ID.
	id, err := platform.CurrentWindowsSessionID()
	if err != nil || id != c.session || id == 0 || !c.active() ||
		c.parent != windows.WTSGetActiveConsoleSessionId() || time.Since(now) > time.Second {
		return 'W'
	}
	if ok, _ := w.backend.Available(); !ok {
		return 'W'
	}
	c.blocker = ""
	result, _, _ := user32DLL.NewProc("ExitWindowsEx").Call(0, 0) // EWX_LOGOFF, no FORCE flags
	if result == 0 {
		c.lastResult = 'F'
		return 'F'
	}
	w.retiring = true
	c.nextCheck = now.Add(45 * time.Second)
	return 'S'
}

// Only background components are allowed on an idle desktop. An arbitrary
// shell, script, hidden editor or unknown process prevents automatic logoff.
func backgroundComponent(name string) bool {
	switch strings.ToLower(name) {
	case "csrss.exe", "winlogon.exe", "fontdrvhost.exe", "dwm.exe", "svchost.exe",
		"explorer.exe", "sihost.exe", "taskhostw.exe", "ctfmon.exe", "chsime.exe",
		"runtimebroker.exe", "searchhost.exe", "startmenuexperiencehost.exe",
		"shellhost.exe", "shellexperiencehost.exe", "textinputhost.exe", "tabtip.exe", "smartscreen.exe",
		"rdpclip.exe", "rdpinput.exe", "securityhealthsystray.exe", "defendersessionhelper.exe",
		"dllhost.exe", "widgets.exe", "widgetservice.exe", "useroobebroker.exe",
		"crossdeviceresume.exe", "crossdeviceservice.exe", "onedrive.sync.service.exe",
		"gameviewer.exe", "gameviewerhealthd.exe", "gameviewerserver.exe",
		"infinisession.exe":
		return true
	}
	return false
}

func shellPanel(hwnd uintptr) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, windowsProcessID(hwnd))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	switch strings.ToLower(filepath.Base(processImagePath(h))) {
	case "searchhost.exe", "startmenuexperiencehost.exe", "textinputhost.exe", "shellhost.exe", "shellexperiencehost.exe", "widgets.exe":
		return true
	}
	return false
}

func childBlocker(session uint32) string {
	// Include minimized windows. Do not make the decision from window titles.
	var handles []uintptr
	if ok, _, _ := procEnumWindows.Call(collectWindowHandle, uintptr(unsafe.Pointer(&handles))); ok == 0 || len(handles) == 0 {
		return "window enumeration"
	}
	for _, hwnd := range handles {
		if !taskbarEligibleWindow(hwnd) {
			continue
		}
		class := getClassName(hwnd)
		switch class {
		case "Progman", "WorkerW", "Shell_TrayWnd", "Shell_SecondaryTrayWnd":
			continue
		case "Windows.UI.Core.CoreWindow":
			// Windows keeps Search and Start panels alive with WS_VISIBLE.
			if shellPanel(hwnd) {
				continue
			}
		}
		return "window class: " + class
	}
	exe, err := os.Executable()
	if err != nil {
		return "worker path"
	}
	extra := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "session-background.txt"))
	if err != nil && !os.IsNotExist(err) {
		return "background configuration"
	}
	for _, name := range strings.Fields(string(data)) {
		extra[strings.ToLower(name)] = true
	}
	return childProcessBlocker(session, extra)
}

// Read session and parent IDs in the same snapshot. ProcessIdToSessionId
// requires query access to every process, including privileged services.
func childProcessBlocker(session uint32, extra map[string]bool) string {
	var buf []byte
	for size := uint32(1 << 20); ; {
		if size > 64<<20 {
			return "process snapshot too large"
		}
		buf = make([]byte, size)
		var used uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &used)
		if err == windows.STATUS_INFO_LENGTH_MISMATCH {
			size = max(size*2, used)
			continue
		}
		if err != nil || used > size {
			return "process enumeration"
		}
		buf = buf[:used]
		break
	}
	seen := false
	self := uintptr(os.Getpid())
	for len(buf) >= int(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})) {
		p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[0]))
		if p.SessionID == session {
			name := strings.ToLower(p.ImageName.String())
			switch {
			case p.UniqueProcessID == self:
				seen = true
			case name == "conhost.exe" && p.InheritedFromUniqueProcessID == self:
			case !backgroundComponent(name) && !extra[name]:
				return "process: " + name
			}
		}
		if p.NextEntryOffset == 0 {
			if seen {
				return ""
			}
			break
		}
		if p.NextEntryOffset > uint32(len(buf)) {
			break
		}
		buf = buf[p.NextEntryOffset:]
	}
	return "incomplete process snapshot"
}
