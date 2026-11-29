//go:build windows

package gui

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// Match a window-specific AUMID first, then packaged process AUMID, then exact
// Win32 process executable path (for unpackaged applications whose taskbar
// AutomationId uses full paths or Known Folder GUID paths).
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
			if id := strings.TrimSpace(windows.UTF16PtrToString(value.Text)); id != "" {
				return expandTaskbarAppID(id, resolveKnownFolderPath)
			}
		}
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(process)
	var length uint32
	if status, _, _ := procGetApplicationUserModelID.Call(uintptr(process), uintptr(unsafe.Pointer(&length)), 0); status == 122 && length > 0 && length <= 512 {
		buffer := make([]uint16, length)
		if status, _, _ := procGetApplicationUserModelID.Call(uintptr(process), uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0]))); status == 0 {
			if id := strings.TrimSpace(windows.UTF16ToString(buffer)); id != "" {
				return id
			}
		}
	}
	return processImagePath(process)
}

func processImagePath(process windows.Handle) string {
	buf := make([]uint16, 1024)
	for range 3 {
		size := uint32(len(buf))
		err := windows.QueryFullProcessImageName(process, 0, &buf[0], &size)
		if err == nil {
			if path := strings.TrimSpace(windows.UTF16ToString(buf[:size])); path != "" {
				return normalizeTaskbarPath(path)
			}
			return ""
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER || len(buf) >= 32768 {
			return ""
		}
		buf = make([]uint16, len(buf)*2)
	}
	return ""
}

var knownFolderCache sync.Map

func resolveKnownFolderPath(guidStr string) (string, bool) {
	key := strings.ToUpper(strings.TrimSpace(guidStr))
	if cached, ok := knownFolderCache.Load(key); ok {
		path := cached.(string)
		return path, path != ""
	}
	guid, err := windows.GUIDFromString(key)
	if err != nil {
		knownFolderCache.Store(key, "")
		return "", false
	}
	folderID := windows.KNOWNFOLDERID(guid)
	path, err := windows.KnownFolderPath(&folderID, 0)
	if err != nil || strings.TrimSpace(path) == "" {
		knownFolderCache.Store(key, "")
		return "", false
	}
	path = normalizeTaskbarPath(path)
	knownFolderCache.Store(key, path)
	return path, true
}

func normalizeTaskbarPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return filepath.Clean(strings.ReplaceAll(path, "/", `\`))
}

func looksLikeWindowsPath(s string) bool {
	if len(s) >= 3 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true
	}
	return strings.HasPrefix(s, `\\`)
}

func expandTaskbarAppID(raw string, resolveKnownFolder func(string) (string, bool)) string {
	id := strings.TrimSpace(raw)
	if len(id) >= len("appid:") && strings.EqualFold(id[:len("appid:")], "appid:") {
		id = strings.TrimSpace(id[len("appid:"):])
	}
	if strings.HasPrefix(id, "{") {
		if end := strings.IndexByte(id, '}'); end > 1 {
			guid := id[:end+1]
			rest := id[end+1:]
			if rest == "" || rest[0] == '\\' || rest[0] == '/' {
				if resolveKnownFolder != nil {
					if base, ok := resolveKnownFolder(guid); ok && base != "" {
						rel := strings.TrimLeft(strings.ReplaceAll(rest, "/", `\`), `\`)
						if rel == "" {
							return normalizeTaskbarPath(base)
						}
						return normalizeTaskbarPath(filepath.Join(base, rel))
					}
				}
			}
		}
	}
	if looksLikeWindowsPath(id) {
		return normalizeTaskbarPath(id)
	}
	return id
}

func taskbarButtonIsMultiWindow(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.Contains(lower, " running windows") {
		return true
	}
	for _, marker := range []string{"个运行窗口", "个正在运行的窗口"} {
		if idx := strings.LastIndex(name, marker); idx > 0 {
			prefix := strings.TrimSpace(name[:idx])
			end := len(prefix)
			start := end
			for start > 0 && prefix[start-1] >= '0' && prefix[start-1] <= '9' {
				start--
			}
			if start < end {
				if count, err := strconv.Atoi(prefix[start:end]); err == nil && count != 1 {
					return true
				}
			}
		}
	}
	return false
}

func stripTaskbarPinnedSuffix(name string) string {
	trimmed := strings.TrimSpace(name)
	for _, suffix := range []string{" - 已固定", ", 已固定", "，已固定", " 已固定", " - pinned", ", pinned", " pinned"} {
		if len(trimmed) >= len(suffix) && strings.EqualFold(trimmed[len(trimmed)-len(suffix):], suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}

func taskbarButtonMatches(name, automationID, title, appID string, uniqueTitle, uniqueApp bool) bool {
	return taskbarButtonMatchesWithResolver(name, automationID, title, appID, uniqueTitle, uniqueApp, resolveKnownFolderPath)
}

func taskbarButtonMatchesWithResolver(name, automationID, title, appID string, uniqueTitle, uniqueApp bool, resolveKnownFolder func(string) (string, bool)) bool {
	name = strings.TrimSpace(name)
	title = strings.TrimSpace(title)
	if taskbarButtonIsMultiWindow(name) {
		return false
	}
	id := expandTaskbarAppID(automationID, resolveKnownFolder)
	normalizedAppID := expandTaskbarAppID(appID, resolveKnownFolder)
	if uniqueApp && normalizedAppID != "" && strings.EqualFold(id, normalizedAppID) {
		return true
	}
	if !uniqueApp || !uniqueTitle || title == "" {
		return false
	}
	baseName := stripTaskbarPinnedSuffix(name)
	for _, suffix := range []string{
		"",
		" - 1 running window",
		", 1 running window",
		" - 1 个运行窗口",
		", 1 个运行窗口",
		"，1 个运行窗口",
		" - 1 个正在运行的窗口",
		", 1 个正在运行的窗口",
		"，1 个正在运行的窗口",
	} {
		if strings.EqualFold(baseName, title+suffix) {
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
