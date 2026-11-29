//go:build windows

package gui

import (
	"strings"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

var (
	procGetGUIThreadInfo = user32DLL.NewProc("GetGUIThreadInfo")
	procMapVirtualKeyW   = user32DLL.NewProc("MapVirtualKeyW")
)

func containsTextNewline(text string) bool { return strings.ContainsAny(text, "\r\n") }

func multilineTypeUnavailable() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
		"keyboard input with newlines requires a verified multiline editor",
		"Target a confirmed multiline edit control or use the set_text control action.", nil)
}

func focusedWindowIn(target uintptr) uintptr {
	root := rootWindow(target)
	thread, _, _ := procGetWindowThreadProcessId.Call(root, 0)
	if thread == 0 {
		return 0
	}
	var info struct {
		Size, Flags                                        uint32
		Active, Focus, Capture, MenuOwner, MoveSize, Caret uintptr
		CaretRect                                          winRect
	}
	info.Size = uint32(unsafe.Sizeof(info))
	const moveSizeOrMenu = 0x1e
	if ok, _, _ := procGetGUIThreadInfo.Call(thread, uintptr(unsafe.Pointer(&info))); ok == 0 ||
		info.Flags&moveSizeOrMenu != 0 || info.Focus == 0 || rootWindow(info.Focus) != root {
		return 0
	}
	return info.Focus
}

func nativeChildAt(root uintptr, x, y int) uintptr {
	const skipInvisibleDisabledTransparent = 0x7
	for depth, hwnd := 0, root; hwnd != 0 && depth < 24; depth++ {
		point := winPoint{X: int32(x), Y: int32(y)}
		if ok, _, _ := procScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&point))); ok == 0 {
			return 0
		}
		packed := uintptr(uint32(point.X)) | uintptr(uint32(point.Y))<<32
		child, _, _ := procChildWindowFromPointEx.Call(hwnd, packed, skipInvisibleDisabledTransparent)
		if child == hwnd {
			return hwnd
		}
		hwnd = child
	}
	return 0
}

func writableMultilineEdit(hwnd uintptr) bool {
	if hwnd == 0 {
		return false
	}
	class := strings.ToLower(getClassName(hwnd))
	if class != "edit" && !strings.HasPrefix(class, "richedit") && !strings.HasPrefix(class, "windowsforms10.edit.") {
		return false
	}
	if enabled, _, _ := procIsWindowEnabled.Call(hwnd); enabled == 0 {
		return false
	}
	const gwlStyle = ^uintptr(15) // -16
	const esMultiline, esReadOnly, esPassword, esWantReturn = 0x4, 0x800, 0x20, 0x1000
	style, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlStyle)
	if style&esMultiline == 0 || style&(esReadOnly|esPassword) != 0 {
		return false
	}
	// In a Win32 dialog, Enter can otherwise invoke the default button.
	return getClassName(rootWindow(hwnd)) != "#32770" || style&esWantReturn != 0
}

func readNativeEditText(hwnd uintptr, buf []uint16) (string, bool) {
	var copied uintptr
	ok, _, _ := procSendMessageTimeoutW.Call(hwnd, wmGetText, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])),
		smtoAbortIfHung, 200, uintptr(unsafe.Pointer(&copied)))
	if ok == 0 || copied >= uintptr(len(buf)-1) {
		return "", false
	}
	return windows.UTF16ToString(buf[:copied]), true
}

func (b *windowsBackend) multilineTypeTarget(snap *StoredSnapshot, x, y int, params protocol.GUIActParams) (uintptr, error) {
	if params.Action != "type" || !containsTextNewline(params.Text) {
		return 0, nil
	}
	var editor uintptr
	if params.X != nil && params.Y != nil {
		if root := snap.Captured.WindowHandle; root != 0 {
			editor = nativeChildAt(rootWindow(root), x, y)
		} else {
			editor = b.windowAt(x, y)
		}
	} else {
		editor = focusedWindowIn(snapshotTarget(snap))
	}
	if !writableMultilineEdit(editor) {
		return 0, multilineTypeUnavailable()
	}
	return editor, nil
}
