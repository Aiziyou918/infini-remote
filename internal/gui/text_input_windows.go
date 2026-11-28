//go:build windows

package gui

import (
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

const maxTextReadback = 65536
const textSettleBudget = 350 * time.Millisecond

func typeDesktopText(target uintptr, text string, expires time.Time, progress *textInputProgress, guard func() error) error {
	want := []rune(text)
	if len(want) == 0 {
		zero := 0
		progress.confirmed = &zero
		return nil
	}
	var sendErr error
	withFocusedTextReader(target, func(read func() (string, bool)) {
		var before string
		known := false
		if read != nil && !strings.ContainsRune(text, '\r') {
			before, known = read()
		}
		deadline := expires
		if known {
			deadline = deadline.Add(-min(textSettleBudget, max(0, time.Until(deadline)/3)))
		}
		sendErr = sendUnicodeText(utf16.Encode(want), progress, func() error {
			if err := guard(); err != nil {
				return err
			}
			if !time.Now().Before(deadline) {
				return protocol.StaleGUIRefError("the input lease reached its text time limit", nil)
			}
			return nil
		})
		if known && progress.injected > 0 {
			progress.confirmed = confirmTypedText(read, before, want[:progress.injected])
		}
	})
	if sendErr == nil && (progress.confirmed == nil || *progress.confirmed == len(want)) {
		return nil
	}
	if progress.injected == 0 {
		return sendErr
	}
	details := map[string]any{"text_runes_injected": progress.injected, "text_runes_requested": len(want)}
	if progress.confirmed != nil {
		details["text_runes_confirmed"] = *progress.confirmed
		details["text_runes_delivered"] = *progress.confirmed
	}
	if sendErr != nil {
		return partialGUIError(sendErr, "text input did not complete", details)
	}
	details["partial"] = true
	return protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectApplied,
		"the verified text differs from the requested text",
		"Observe the target and use only the confirmed count when resuming.", details)
}

func confirmTypedText(read func() (string, bool), before string, wanted []rune) *int {
	deadline := time.Now().Add(textSettleBudget)
	baseline := []rune(normalizeControlText(before))
	var confirmed *int
	for {
		if after, ok := read(); ok {
			if count, matched := confirmedTextPrefix(baseline, []rune(normalizeControlText(after)), wanted); matched {
				confirmed = &count
				if count == len(wanted) {
					break
				}
			} else {
				confirmed = nil
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return confirmed
}

// Infer a progress count only when the inserted text is the corresponding prefix.
// Unchanged non-empty values could mean a selection was replaced by identical text.
func confirmedTextPrefix(before, after, wanted []rune) (int, bool) {
	if slices.Equal(before, after) {
		return 0, len(before) == 0
	}
	prefix := 0
	for prefix < min(len(before), len(after)) && before[prefix] == after[prefix] {
		prefix++
	}
	i, j := len(before), len(after)
	for i > prefix && j > prefix && before[i-1] == after[j-1] {
		i--
		j--
	}
	inserted := after[prefix:j]
	return len(inserted), len(inserted) > 0 && len(inserted) <= len(wanted) && slices.Equal(inserted, wanted[:len(inserted)])
}

func withFocusedTextReader(target uintptr, use func(read func() (string, bool))) {
	called := false
	_ = withUIAutomationClient(func(client *uiaObject) error {
		var focused, walker *uiaObject
		if uiaFailed(client.call(uiaGetFocusedElement, uintptr(unsafe.Pointer(&focused)))) || focused == nil {
			return nil
		}
		defer focused.call(comRelease)
		var controlType int32
		password, known := focused.getBool(uiaCurrentPassword)
		if !known || password || uiaFailed(focused.call(uiaCurrentControlType, uintptr(unsafe.Pointer(&controlType)))) ||
			(controlType != 50004 && controlType != 50030) { // Edit, Document
			return nil
		}
		if uiaFailed(client.call(uiaControlViewWalker, uintptr(unsafe.Pointer(&walker)))) || walker == nil {
			return nil
		}
		defer walker.call(comRelease)
		if !automationElementInWindow(walker, focused, rootWindow(target)) {
			return nil
		}
		if value := focused.pattern(10002, &iidUIAutomationValue); value != nil {
			defer value.call(comRelease)
			called = true
			use(func() (string, bool) {
				result, ok := value.getString(uiaCurrentValue, maxTextReadback)
				return result, ok && len(result) < maxTextReadback
			})
		} else if pattern := focused.pattern(10014, &iidUIAutomationText); pattern != nil {
			defer pattern.call(comRelease)
			called = true
			use(func() (string, bool) { return automationText(pattern) })
		}
		return nil
	})
	if !called {
		use(nil)
	}
}

func automationElementInWindow(walker, element *uiaObject, target uintptr) bool {
	current := element
	for depth := 0; depth < 24 && current != nil; depth++ {
		var hwnd uintptr
		var parent *uiaObject
		current.call(uiaCurrentWindowHandle, uintptr(unsafe.Pointer(&hwnd)))
		matched := hwnd != 0 && rootWindow(hwnd) == target
		if !matched && depth < 23 {
			walker.call(uiaParent, uintptr(unsafe.Pointer(current)), uintptr(unsafe.Pointer(&parent)))
		}
		if current != element {
			current.call(comRelease)
		}
		if matched {
			return true
		}
		current = parent
	}
	return false
}

func automationText(pattern *uiaObject) (string, bool) {
	var document *uiaObject
	if uiaFailed(pattern.call(uiaDocumentRange, uintptr(unsafe.Pointer(&document)))) || document == nil {
		return "", false
	}
	defer document.call(comRelease)
	var value *uint16
	if uiaFailed(document.call(uiaRangeGetText, maxTextReadback, uintptr(unsafe.Pointer(&value)))) {
		return "", false
	}
	if value == nil {
		return "", true
	}
	defer procSysFreeString.Call(uintptr(unsafe.Pointer(value)))
	length, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(value)))
	if length >= maxTextReadback {
		return "", false
	}
	return windows.UTF16ToString(unsafe.Slice(value, int(length))), true
}
