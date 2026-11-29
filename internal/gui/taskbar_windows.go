//go:build windows

package gui

import (
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

var (
	procGetShellWindow              = user32DLL.NewProc("GetShellWindow")
	procSHGetPropertyStoreForWindow = windows.NewLazySystemDLL("shell32.dll").NewProc("SHGetPropertyStoreForWindow")
	procGetApplicationUserModelID   = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetApplicationUserModelId")
	procPropVariantClear            = ole32.NewProc("PropVariantClear")
	propertyStoreIID                = windows.GUID{Data1: 0x886d8eeb, Data2: 0x8cf2, Data3: 0x4446, Data4: [8]byte{0x8d, 0x02, 0xcd, 0xba, 0x1d, 0xbd, 0xcf, 0x99}}
	appUserModelIDKey               = struct {
		Format windows.GUID
		ID     uint32
	}{windows.GUID{Data1: 0x9f4c2855, Data2: 0x9f79, Data3: 0x4b39, Data4: [8]byte{0xa8, 0xd0, 0xe1, 0xd4, 0x2d, 0xe1, 0xd5, 0xf3}}, 5}
)

type taskbarButton struct {
	bar                uintptr
	name, automationID string
	runtimeID          []int32
	bounds             winRect
}

func windowsProcessID(hwnd uintptr) uint32 {
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid
}

var enumTopLevelWindows = syscall.NewCallback(func(hwnd, param uintptr) uintptr {
	handles := (*[]uintptr)(*(*unsafe.Pointer)(unsafe.Pointer(&param)))
	*handles = append(*handles, hwnd)
	return 1
})

func topLevelWindows() []uintptr {
	var result []uintptr
	procEnumWindows.Call(enumTopLevelWindows, uintptr(unsafe.Pointer(&result)))
	return result
}

func taskbarEligibleWindow(hwnd uintptr) bool {
	visible, _, _ := procIsWindowVisible.Call(hwnd)
	style, _, _ := procGetWindowLongPtrW.Call(hwnd, ^uintptr(19))                             // GWL_EXSTYLE
	owner, _, _ := procGetWindow.Call(hwnd, 4)                                                // GW_OWNER
	return visible != 0 && style&wsExToolWindow == 0 && (owner == 0 || style&0x00040000 != 0) // WS_EX_APPWINDOW
}

// Match a window-specific ID first, falling back to packaged process identity.
// A missing ID is not inferred from executable or application display names.
func taskbarAppID(hwnd uintptr, pid uint32) string {
	var store *uiaObject
	if hr, _, _ := procSHGetPropertyStoreForWindow.Call(hwnd, uintptr(unsafe.Pointer(&propertyStoreIID)), uintptr(unsafe.Pointer(&store))); !uiaFailed(hr) && store != nil {
		defer store.call(comRelease)
		var value struct {
			Type uint16
			_    [3]uint16
			Text *uint16
			_    uintptr
		}
		defer procPropVariantClear.Call(uintptr(unsafe.Pointer(&value)))
		const getValue = 5
		if hr := store.call(getValue, uintptr(unsafe.Pointer(&appUserModelIDKey)), uintptr(unsafe.Pointer(&value))); !uiaFailed(hr) && value.Type == 31 && value.Text != nil {
			return windows.UTF16PtrToString(value.Text)
		}
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(process)
	var length uint32
	if status, _, _ := procGetApplicationUserModelID.Call(uintptr(process), uintptr(unsafe.Pointer(&length)), 0); status != 122 || length > 512 {
		return ""
	}
	buffer := make([]uint16, length)
	if len(buffer) == 0 {
		return ""
	}
	if status, _, _ := procGetApplicationUserModelID.Call(uintptr(process), uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0]))); status == 0 {
		return windows.UTF16ToString(buffer)
	}
	return ""
}

func taskbarButtonMatches(name, automationID, title, appID string, uniqueTitle, uniqueApp bool) bool {
	name = strings.TrimSpace(name)
	title = strings.TrimSpace(title)
	if strings.HasSuffix(strings.ToLower(name), " running windows") {
		return false
	}
	id := strings.TrimSpace(automationID)
	if strings.HasPrefix(strings.ToLower(id), "appid:") {
		id = strings.TrimSpace(id[len("appid:"):])
	}
	if uniqueApp && appID != "" && strings.EqualFold(id, appID) {
		return true
	}
	if !uniqueApp || !uniqueTitle || title == "" {
		return false
	}
	for _, suffix := range []string{"", " - 1 running window", ", 1 running window", " - 1 个正在运行的窗口", "，1 个正在运行的窗口"} {
		if strings.EqualFold(name, title+suffix) {
			return true
		}
	}
	return false
}

func taskbarButtonAtElement(element *uiaObject, bar uintptr) (taskbarButton, bool) {
	var controlType int32
	var bounds winRect
	if uiaFailed(element.call(uiaCurrentControlType, uintptr(unsafe.Pointer(&controlType)))) || controlType != 50000 || // Button
		uiaFailed(element.call(uiaCurrentBounds, uintptr(unsafe.Pointer(&bounds)))) || bounds.Right <= bounds.Left || bounds.Bottom <= bounds.Top {
		return taskbarButton{}, false
	}
	enabled, enabledKnown := element.getBool(uiaCurrentEnabled)
	offscreen, offscreenKnown := element.getBool(uiaCurrentOffscreen)
	if !enabledKnown || !enabled || !offscreenKnown || offscreen {
		return taskbarButton{}, false
	}
	name, _ := element.getString(uiaCurrentName, 1024)
	id, _ := element.getString(uiaCurrentAutomationID, 1024)
	runtimeID := element.runtimeID()
	return taskbarButton{bar, name, id, runtimeID, bounds}, len(runtimeID) != 0
}

func findTaskbarButton(target uintptr) (taskbarButton, bool) {
	return findTaskbarButtonWithFilter(target, nil)
}

func findTaskbarButtonWithFilter(target uintptr, preferred func(taskbarButton) bool) (taskbarButton, bool) {
	var fallback taskbarButton
	hasFallback := false
	shell, _, _ := procGetShellWindow.Call()
	shellPID, targetPID := windowsProcessID(shell), windowsProcessID(target)
	if shellPID == 0 || targetPID == 0 || !taskbarEligibleWindow(target) {
		return fallback, false
	}
	allWindows := topLevelWindows()
	title := getWindowText(target)
	var appID string
	uniqueTitle, uniqueApp := true, true
	// Window properties use COM. Initialize once for the complete identity scan.
	if err := withUIAutomationClient(func(*uiaObject) error {
		appID = taskbarAppID(target, targetPID)
		for _, hwnd := range allWindows {
			if hwnd == target || !taskbarEligibleWindow(hwnd) {
				continue
			}
			pid := windowsProcessID(hwnd)
			if pid == shellPID && targetPID != shellPID {
				continue
			}
			if title != "" && strings.EqualFold(getWindowText(hwnd), title) {
				uniqueTitle = false
			}
			if appID == "" {
				uniqueApp = uniqueApp && pid != targetPID
			} else {
				otherID := taskbarAppID(hwnd, pid)
				if strings.EqualFold(otherID, appID) || (otherID == "" && pid == targetPID) {
					uniqueApp = false
				}
			}
		}
		return nil
	}); err != nil || !uniqueApp {
		return fallback, false
	}
	for _, bar := range allWindows {
		class := getClassName(bar)
		if (class != "Shell_TrayWnd" && class != "Shell_SecondaryTrayWnd") || windowsProcessID(bar) != shellPID {
			continue
		}
		barBounds, ok := windowRect(bar)
		if !ok {
			continue
		}
		var button taskbarButton
		matches := 0
		err := withUIAutomation(bar, func(walker, root *uiaObject) {
			walkUIAutomation(walker, root, func(element *uiaObject) bool {
				candidate, ok := taskbarButtonAtElement(element, bar)
				if ok && rectContains(barBounds, candidate.bounds) && taskbarButtonMatches(candidate.name, candidate.automationID, title, appID, uniqueTitle, uniqueApp) {
					button = candidate
					matches++
				}
				return matches > 1
			})
		})
		if err == nil && matches == 1 {
			if preferred == nil || preferred(button) {
				return button, true
			}
			if !hasFallback {
				fallback, hasFallback = button, true
			}
		}
	}
	return fallback, hasFallback
}

func rectContains(outer, inner winRect) bool {
	return inner.Left >= outer.Left && inner.Top >= outer.Top && inner.Right <= outer.Right && inner.Bottom <= outer.Bottom
}

func windowCoveredByForeground(target, foreground uintptr) bool {
	if target == 0 || foreground == 0 || target == foreground {
		return false
	}
	style, _, _ := procGetWindowLongPtrW.Call(foreground, ^uintptr(19))
	if style&(wsExLayered|wsExTransparent) != 0 {
		return false
	}
	targetRect, ok := windowRect(target)
	foregroundRect, fgOK := windowRect(foreground)
	if !ok || !fgOK || !rectContains(foregroundRect, targetRect) {
		return false
	}
	for above := previousApplicationWindow(target); above != 0; above = previousApplicationWindow(above) {
		if above == foreground {
			return true
		}
	}
	return false
}

func (button taskbarButton) unchanged() bool {
	matched := false
	_ = withUIAutomation(button.bar, func(walker, root *uiaObject) {
		walkUIAutomation(walker, root, func(element *uiaObject) bool {
			candidate, ok := taskbarButtonAtElement(element, button.bar)
			matched = ok && slices.Equal(candidate.runtimeID, button.runtimeID) && candidate.bounds == button.bounds &&
				candidate.automationID == button.automationID && candidate.name == button.name
			return matched
		})
	})
	return matched
}

func (b *windowsBackend) tryTaskbarActivate(target, foreground uintptr, lease *desktopLease, guard func() error) (bool, error) {
	button, ok := findTaskbarButtonWithFilter(target, func(candidate taskbarButton) bool {
		x := int(candidate.bounds.Left+candidate.bounds.Right) / 2
		y := int(candidate.bounds.Top+candidate.bounds.Bottom) / 2
		return !b.pointOnUsageButton(x, y) && rootWindow(b.windowAt(x, y)) == candidate.bar
	})
	if err := guard(); err != nil {
		return false, err
	}
	if !ok {
		return false, controlUnavailable("no visible, unambiguous taskbar button belongs to the target window")
	}
	r := button.bounds
	capture := protocol.Rect{X: int(r.Left), Y: int(r.Top), W: int(r.Right - r.Left), H: int(r.Bottom - r.Top)}
	before, err := captureScreenOrWindow(0, capture)
	if err != nil {
		return false, controlUnavailable("could not capture the target taskbar button")
	}
	x, y := capture.X+capture.W/2, capture.Y+capture.H/2
	if !button.unchanged() {
		return false, controlUnavailable("the target taskbar button changed or is hidden")
	}
	after, err := captureScreenOrWindow(0, capture)
	if err != nil || !imagePatchMatches(before, after, capture.W/2, capture.H/2, nil) {
		return false, controlUnavailable("the picture of the target taskbar button changed")
	}
	if b.pointOnUsageButton(x, y) || rootWindow(b.windowAt(x, y)) != button.bar {
		return false, controlUnavailable("the verified taskbar button is no longer clickable")
	}
	if err := guard(); err != nil {
		return false, err
	}
	if err := b.validateForeground(foreground); err != nil {
		return false, err
	}
	lease.pointerUsed.Store(true)
	if err := sendClick(x, y, "click"); err != nil {
		return true, err
	}
	return true, nil
}
