//go:build windows

package gui

import (
	"fmt"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	ole32                  = windows.NewLazySystemDLL("ole32.dll")
	oleaut32               = windows.NewLazySystemDLL("oleaut32.dll")
	procCoInitializeEx     = ole32.NewProc("CoInitializeEx")
	procCoUninitialize     = ole32.NewProc("CoUninitialize")
	procCoCreateInstance   = ole32.NewProc("CoCreateInstance")
	procSysAllocStringLen  = oleaut32.NewProc("SysAllocStringLen")
	procSysFreeString      = oleaut32.NewProc("SysFreeString")
	procSysStringLen       = oleaut32.NewProc("SysStringLen")
	procSafeArrayGetLBound = oleaut32.NewProc("SafeArrayGetLBound")
	procSafeArrayGetUBound = oleaut32.NewProc("SafeArrayGetUBound")
	procSafeArrayAccess    = oleaut32.NewProc("SafeArrayAccessData")
	procSafeArrayUnaccess  = oleaut32.NewProc("SafeArrayUnaccessData")
	procSafeArrayDestroy   = oleaut32.NewProc("SafeArrayDestroy")

	clsidCUIAutomation8   = windows.GUID{Data1: 0xe22ad333, Data2: 0xb25f, Data3: 0x460c, Data4: [8]byte{0x83, 0xd0, 0x05, 0x81, 0x10, 0x73, 0x95, 0xc9}}
	iidIUIAutomation2     = windows.GUID{Data1: 0x34723aff, Data2: 0x0c9d, Data3: 0x49d0, Data4: [8]byte{0x98, 0x96, 0x7a, 0xb5, 0x2d, 0xf8, 0xcd, 0x8a}}
	iidUIAutomationValue  = windows.GUID{Data1: 0xa94cd8b1, Data2: 0x0844, Data3: 0x4cd6, Data4: [8]byte{0x9d, 0x2d, 0x64, 0x05, 0x37, 0xab, 0x39, 0xe9}}
	iidUIAutomationText   = windows.GUID{Data1: 0x32eba289, Data2: 0x3583, Data3: 0x42c9, Data4: [8]byte{0x9c, 0x59, 0x3b, 0x6d, 0x9a, 0x1e, 0x9b, 0x6a}}
	iidUIAutomationInvoke = windows.GUID{Data1: 0xfb377fbe, Data2: 0x8ea6, Data3: 0x46d5, Data4: [8]byte{0x9c, 0x73, 0x64, 0x99, 0x64, 0x2d, 0x30, 0x59}}
)

// These slots follow the COM interfaces in UIAutomationClient.h.
const (
	comRelease = 2

	uiaElementFromHandle     = 6
	uiaGetFocusedElement     = 8
	uiaControlViewWalker     = 14
	uiaSetConnectionTimeout  = 61
	uiaSetTransactionTimeout = 63

	uiaRuntimeID           = 4
	uiaCurrentPatternAs    = 14
	uiaCurrentControlType  = 21
	uiaCurrentName         = 23
	uiaCurrentEnabled      = 28
	uiaCurrentAutomationID = 29
	uiaCurrentClassName    = 30
	uiaCurrentPassword     = 35
	uiaCurrentWindowHandle = 36
	uiaCurrentOffscreen    = 38
	uiaCurrentBounds       = 43

	uiaParent          = 3
	uiaFirstChild      = 4
	uiaNextSibling     = 6
	uiaInvoke          = 3
	uiaSetValue        = 3
	uiaCurrentValue    = 4
	uiaCurrentReadOnly = 5
	uiaDocumentRange   = 7
	uiaRangeGetText    = 12
)

type uiaObject struct{ vtable *[64]uintptr }

//go:uintptrescapes
func (o *uiaObject) call(slot int, args ...uintptr) uintptr {
	ret, _, _ := syscall.SyscallN(o.vtable[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return ret
}

func uiaFailed(hresult uintptr) bool { return int32(hresult) < 0 }

func withUIAutomation(rootHWND uintptr, use func(walker, root *uiaObject)) error {
	return withUIAutomationClient(func(client *uiaObject) error {
		var root, walker *uiaObject
		if hr := client.call(uiaElementFromHandle, rootHWND, uintptr(unsafe.Pointer(&root))); uiaFailed(hr) || root == nil {
			return fmt.Errorf("find UI Automation root: 0x%08x", uint32(hr))
		}
		defer root.call(comRelease)
		if hr := client.call(uiaControlViewWalker, uintptr(unsafe.Pointer(&walker))); uiaFailed(hr) || walker == nil {
			return fmt.Errorf("get UI Automation control view: 0x%08x", uint32(hr))
		}
		defer walker.call(comRelease)
		use(walker, root)
		return nil
	})
}

func withUIAutomationClient(use func(client *uiaObject) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := procCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
	if uiaFailed(hr) {
		return fmt.Errorf("initialize UI Automation COM apartment: 0x%08x", uint32(hr))
	}
	defer procCoUninitialize.Call()

	var client *uiaObject
	hr, _, _ = procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidCUIAutomation8)), 0, 1, // CLSCTX_INPROC_SERVER
		uintptr(unsafe.Pointer(&iidIUIAutomation2)), uintptr(unsafe.Pointer(&client)),
	)
	if uiaFailed(hr) || client == nil {
		return fmt.Errorf("create UI Automation client: 0x%08x", uint32(hr))
	}
	defer client.call(comRelease)
	client.call(uiaSetConnectionTimeout, 300)
	client.call(uiaSetTransactionTimeout, 300)
	return use(client)
}

func walkUIAutomation(walker, root *uiaObject, visit func(*uiaObject) bool) {
	remaining := 240
	deadline := time.Now().Add(900 * time.Millisecond)
	var walk func(*uiaObject, int) bool
	walk = func(element *uiaObject, depth int) bool {
		if remaining == 0 || time.Now().After(deadline) || visit(element) {
			return true
		}
		remaining--
		if depth == 24 {
			return false
		}
		var child *uiaObject
		walker.call(uiaFirstChild, uintptr(unsafe.Pointer(element)), uintptr(unsafe.Pointer(&child)))
		for child != nil {
			stop := walk(child, depth+1)
			var next *uiaObject
			if !stop {
				walker.call(uiaNextSibling, uintptr(unsafe.Pointer(child)), uintptr(unsafe.Pointer(&next)))
			}
			child.call(comRelease)
			if stop {
				return true
			}
			child = next
		}
		return false
	}
	walk(root, 0)
}

func (element *uiaObject) runtimeID() []int32 {
	var array uintptr
	if hr := element.call(uiaRuntimeID, uintptr(unsafe.Pointer(&array))); uiaFailed(hr) || array == 0 {
		return nil
	}
	defer procSafeArrayDestroy.Call(array)
	var lower, upper int32
	a, _, _ := procSafeArrayGetLBound.Call(array, 1, uintptr(unsafe.Pointer(&lower)))
	b, _, _ := procSafeArrayGetUBound.Call(array, 1, uintptr(unsafe.Pointer(&upper)))
	length := int64(upper) - int64(lower) + 1
	if uiaFailed(a) || uiaFailed(b) || length < 1 || length > 64 {
		return nil
	}
	var elements *int32
	if hr, _, _ := procSafeArrayAccess.Call(array, uintptr(unsafe.Pointer(&elements))); uiaFailed(hr) || elements == nil {
		return nil
	}
	defer procSafeArrayUnaccess.Call(array)
	return slices.Clone(unsafe.Slice(elements, int(length)))
}

func (element *uiaObject) pattern(id uintptr, iid *windows.GUID) *uiaObject {
	var pattern *uiaObject
	if uiaFailed(element.call(uiaCurrentPatternAs, id, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&pattern)))) {
		return nil
	}
	return pattern
}

func (o *uiaObject) getBool(slot int) (value bool, ok bool) {
	var result int32
	hr := o.call(slot, uintptr(unsafe.Pointer(&result)))
	return result != 0, !uiaFailed(hr)
}

func (o *uiaObject) getString(slot, maxLength int) (string, bool) {
	value, _, ok := o.getBoundedString(slot, maxLength)
	return value, ok
}

func (o *uiaObject) getBoundedString(slot, maxLength int) (string, bool, bool) {
	var value *uint16
	if uiaFailed(o.call(slot, uintptr(unsafe.Pointer(&value)))) {
		return "", false, false
	}
	if value == nil {
		return "", false, true
	}
	defer procSysFreeString.Call(uintptr(unsafe.Pointer(value)))
	length, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(value)))
	truncated := maxLength >= 0 && length > uintptr(maxLength)
	if truncated {
		length = uintptr(maxLength)
	}
	return windows.UTF16ToString(unsafe.Slice(value, int(length))), truncated, true
}

func automationControls(hwnd uintptr, origin protocol.Rect, width, height int) []StoredControl {
	var controls []StoredControl
	layout := &CapturedSnapshot{ScreenBounds: origin, ImageWidth: width, ImageHeight: height}
	_ = withUIAutomation(hwnd, func(walker, root *uiaObject) {
		walkUIAutomation(walker, root, func(element *uiaObject) bool {
			if offscreen, _ := element.getBool(uiaCurrentOffscreen); offscreen {
				return false
			}
			if password, _ := element.getBool(uiaCurrentPassword); password {
				return false
			}
			invoke := element.pattern(10000, &iidUIAutomationInvoke)
			value := element.pattern(10002, &iidUIAutomationValue)
			if invoke == nil && value == nil {
				return false
			}
			if invoke != nil {
				invoke.call(comRelease)
			}
			var text string
			var valueTruncated bool
			if value != nil {
				text, valueTruncated, _ = value.getBoundedString(uiaCurrentValue, maxObservedControlValue)
				value.call(comRelease)
			}
			id := element.runtimeID()
			var bounds winRect
			if len(id) == 0 || uiaFailed(element.call(uiaCurrentBounds, uintptr(unsafe.Pointer(&bounds)))) || bounds.Right <= bounds.Left || bounds.Bottom <= bounds.Top {
				return false
			}
			var native uintptr
			var controlType int32
			element.call(uiaCurrentWindowHandle, uintptr(unsafe.Pointer(&native)))
			element.call(uiaCurrentControlType, uintptr(unsafe.Pointer(&controlType)))
			name, _ := element.getString(uiaCurrentName, 512)
			class, _ := element.getString(uiaCurrentClassName, 256)
			enabled, _ := element.getBool(uiaCurrentEnabled)
			roles := map[int32]string{50000: "button", 50002: "checkbox", 50003: "combobox", 50004: "edit", 50005: "link", 50011: "menuitem", 50019: "tab"}
			role := roles[controlType]
			if role == "" {
				role = "control"
			}
			controls = append(controls, StoredControl{
				Handle: native, uiaID: id,
				Public: protocol.GUIControl{
					Ref: fmt.Sprintf("uia%d", len(controls)+1), Name: name, Role: role, Class: class, Value: text, Enabled: enabled,
					ValueTruncated: valueTruncated,
					Bounds:         controlImageBounds(layout, bounds),
				},
			})
			return len(controls) == 80
		})
	})
	return controls
}

func actAutomationControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, beforeCall func() error, expectedValue *string) (string, error) {
	var result error
	found := false
	err := withUIAutomation(snapshotTarget(snap), func(walker, root *uiaObject) {
		walkUIAutomation(walker, root, func(element *uiaObject) bool {
			if !slices.Equal(element.runtimeID(), ctrl.uiaID) {
				return false
			}
			found = true
			name, known := element.getString(uiaCurrentName, 512)
			var bounds winRect
			if !known || name != ctrl.Public.Name || uiaFailed(element.call(uiaCurrentBounds, uintptr(unsafe.Pointer(&bounds)))) ||
				controlImageBounds(snap.Captured, bounds) != ctrl.Public.Bounds {
				result = protocol.StaleGUIRefError("UI Automation control name or position changed since observation", map[string]any{"control_ref": ctrl.Public.Ref})
				return true
			}
			result = invokeAutomationPattern(element, params, beforeCall, expectedValue)
			return true
		})
	})
	if err != nil {
		return "", controlUnavailable(err.Error())
	}
	if !found {
		return "", protocol.StaleGUIRefError("UI Automation control no longer belongs to the observed window", map[string]any{"control_ref": ctrl.Public.Ref})
	}
	if result != nil {
		return "", result
	}
	return "ui_automation", nil
}

func invokeAutomationPattern(element *uiaObject, params protocol.GUIActParams, beforeCall func() error, expectedValue *string) error {
	if enabled, _ := element.getBool(uiaCurrentEnabled); !enabled {
		return controlUnavailable("the UI Automation control is disabled")
	}
	switch params.Action {
	case "click", "invoke":
		invoke := element.pattern(10000, &iidUIAutomationInvoke)
		if invoke == nil {
			return controlUnavailable("the control does not expose UI Automation Invoke")
		}
		defer invoke.call(comRelease)
		if err := beforeCall(); err != nil {
			return err
		}
		if hr := invoke.call(uiaInvoke); uiaFailed(hr) {
			return protocol.OutcomeUnknownError(fmt.Sprintf("UI Automation Invoke failed (0x%08x)", uint32(hr)), nil)
		}
		return nil
	case "type", "set_text":
		password, known := element.getBool(uiaCurrentPassword)
		if !known || password {
			return controlUnavailable("the control does not expose an editable UI Automation text value")
		}
		value := element.pattern(10002, &iidUIAutomationValue)
		if value == nil {
			return controlUnavailable("the control does not expose UI Automation Value")
		}
		defer value.call(comRelease)
		if readOnly, ok := value.getBool(uiaCurrentReadOnly); !ok || readOnly {
			return controlUnavailable("the UI Automation value is read-only")
		}
		text, err := windows.UTF16FromString(params.Text)
		if err != nil {
			return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "text contains a NUL character", "", nil)
		}
		bstr, _, err := procSysAllocStringLen.Call(uintptr(unsafe.Pointer(&text[0])), uintptr(len(text)-1))
		if bstr == 0 {
			return controlUnavailable(fmt.Sprintf("allocate UI Automation text value: %v", err))
		}
		defer procSysFreeString.Call(bstr)
		if expectedValue != nil {
			// Do not overwrite a draft edited after the background observation.
			current, truncated, ok := value.getBoundedString(uiaCurrentValue, maxObservedControlValue)
			if !ok || truncated || current != *expectedValue {
				return protocol.StaleGUIRefError("background value changed since observation", nil)
			}
		}
		if err := beforeCall(); err != nil {
			return err
		}
		if hr := value.call(uiaSetValue, bstr); uiaFailed(hr) {
			return protocol.OutcomeUnknownError(fmt.Sprintf("UI Automation SetValue failed (0x%08x)", uint32(hr)), nil)
		}
		if actual, ok := value.getString(uiaCurrentValue, 2*len(text)); !ok || normalizeControlText(actual) != normalizeControlText(params.Text) {
			return protocol.OutcomeUnknownError("the UI Automation value could not be verified after SetValue", nil)
		}
		return nil
	}
	return controlUnavailable("unsupported UI Automation action")
}
