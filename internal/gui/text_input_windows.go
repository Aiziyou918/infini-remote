//go:build windows

package gui

import (
	"errors"
	"slices"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

const maxTextReadback = 65536
const (
	textInputDrain          = 200 * time.Millisecond
	textBackpressureDrain   = 350 * time.Millisecond
	textRestoreHeadroom     = 300 * time.Millisecond
	textMaxInFlightRunes    = 24
	textReadbackTimeout     = 2500 * time.Millisecond
	textReadbackQuiet       = 300 * time.Millisecond
	textResumeHint          = "Re-observe the current control value before resuming. Readback counts describe an observation, and pending input may still reach the control."
	textLongInputResumeHint = "Re-observe the current control value before resuming, or prefer the set_text control action for long text."
)

var errTextLeaseLimit = errors.New("the input lease reached its text time limit")

func typeDesktopText(target uintptr, text string, expires time.Time, progress *textInputProgress, guard func() error) error {
	want := []rune(text)
	if len(want) == 0 {
		zero := 0
		progress.confirmed = &zero
		progress.verification = protocol.GUITextSettled
		if progress.release != nil {
			progress.release()
		}
		return nil
	}
	var err error
	withFocusedTextReader(target, func(read func() (string, bool)) {
		err = typeDesktopTextWithSender(want, expires, progress, guard, read, sendUnicodeBatch)
	})
	return err
}

func typeDesktopTextWithSender(
	want []rune,
	expires time.Time,
	progress *textInputProgress,
	guard func() error,
	read func() (string, bool),
	sendBatch func(units []uint16) (int, error),
) error {
	progress.verification = protocol.GUITextUnavailable
	var before string
	known := false
	if read != nil && !slices.Contains(want, '\r') {
		before, known = read()
	}
	baseline := []rune(normalizeControlText(before))
	totalBudget := max(0, time.Until(expires))
	restoreHeadroom := min(textRestoreHeadroom, totalBudget/5)
	drainBudget := min(textInputDrain, totalBudget/3)
	if known {
		drainBudget = min(textBackpressureDrain, max(0, (totalBudget-restoreHeadroom)/3))
	}
	drainDeadline := expires.Add(-restoreHeadroom)
	injectDeadline := drainDeadline.Add(-drainBudget)

	perUnitDelay := 3 * time.Millisecond
	if known {
		perUnitDelay = 2 * time.Millisecond
	}
	readConfirmed := func(injected int) (int, bool) {
		after, ok := read()
		if !ok {
			return 0, false
		}
		afterRunes := []rune(normalizeControlText(after))
		if slices.Equal(baseline, afterRunes) {
			return 0, true
		}
		return confirmedTextPrefix(baseline, afterRunes, want[:injected])
	}

	units := utf16.Encode(want)
	unitsDelivered := 0
	lastConfirmed := 0
	trackBackpressure := known
	startedAt := time.Now()
	var sendErr error

	for unitsDelivered < len(units) {
		if err := guard(); err != nil {
			sendErr = err
			break
		}
		if !time.Now().Before(injectDeadline) {
			sendErr = errTextLeaseLimit
			break
		}
		for trackBackpressure && progress.injected-lastConfirmed >= textMaxInFlightRunes {
			count, trackable := readConfirmed(progress.injected)
			if !trackable {
				trackBackpressure = false
				perUnitDelay = 3 * time.Millisecond
				break
			}
			lastConfirmed = count
			if progress.injected-lastConfirmed < textMaxInFlightRunes {
				break
			}
			if !time.Now().Before(injectDeadline) {
				sendErr = errTextLeaseLimit
				break
			}
			time.Sleep(15 * time.Millisecond)
			if err := guard(); err != nil {
				sendErr = err
				break
			}
		}
		if sendErr != nil {
			break
		}
		end := min(len(units), unitsDelivered+8)
		if end < len(units) && units[end-1] >= 0xd800 && units[end-1] <= 0xdbff {
			end++
		}
		delivered, err := sendBatch(units[unitsDelivered:end])
		unitsDelivered += delivered
		progress.injected = completedTextRunes(units[:unitsDelivered])
		if err != nil {
			sendErr = err
			break
		}
		if unitsDelivered < len(units) {
			targetTime := startedAt.Add(time.Duration(unitsDelivered) * perUnitDelay)
			if wait := time.Until(targetTime); wait > 0 {
				time.Sleep(wait)
			}
		}
	}

	leaseLimitHit := errors.Is(sendErr, errTextLeaseLimit)
	if progress.injected > 0 && (sendErr == nil || leaseLimitHit) {
		// Wait for already queued keystrokes to land in the target control before
		// restoring foreground focus, preventing dropped characters or cross-window leaks.
		if trackBackpressure {
			for {
				if count, trackable := readConfirmed(progress.injected); !trackable {
					trackBackpressure = false
					break
				} else if count >= progress.injected {
					break
				}
				if !time.Now().Before(drainDeadline) {
					break
				}
				time.Sleep(15 * time.Millisecond)
				if err := guard(); err != nil {
					sendErr = err
					leaseLimitHit = false
					break
				}
			}
		}
		if !trackBackpressure && (sendErr == nil || leaseLimitHit) {
			blindEnd := time.Now().Add(min(textInputDrain, max(0, time.Until(drainDeadline))))
			for time.Now().Before(blindEnd) {
				time.Sleep(15 * time.Millisecond)
				if err := guard(); err != nil {
					sendErr = err
					leaseLimitHit = false
					break
				}
			}
		}
	}
	if progress.release != nil {
		progress.release()
	}
	if known && progress.injected > 0 {
		progress.confirmed, progress.verification = confirmTypedText(read, before, want[:progress.injected], textReadbackTimeout, textReadbackQuiet)
	}
	if sendErr == nil && progress.verification != protocol.GUITextPending {
		return nil
	}
	if progress.injected == 0 {
		if leaseLimitHit {
			return protocol.StaleGUIRefError(errTextLeaseLimit.Error(), nil)
		}
		return sendErr
	}
	details := map[string]any{
		"text_runes_injected": progress.injected, "text_runes_requested": len(want),
		"text_verification": progress.verification,
	}
	if progress.confirmed != nil {
		details["text_runes_confirmed"] = *progress.confirmed
		details["text_runes_delivered"] = *progress.confirmed
	}
	if sendErr != nil {
		cause := sendErr
		hint := textResumeHint
		if leaseLimitHit {
			cause = protocol.StaleGUIRefError(errTextLeaseLimit.Error(), nil)
			hint = textLongInputResumeHint
		}
		err := partialGUIError(cause, "text input did not complete", details)
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			rpcErr.RecoveryHint = hint
		}
		return err
	}
	details["partial"] = true
	return protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectApplied,
		"the control did not settle on the submitted text before the readback deadline", textResumeHint, details)
}

func confirmTypedText(read func() (string, bool), before string, wanted []rune, timeout, quiet time.Duration) (*int, protocol.GUITextVerification) {
	deadline := time.Now().Add(timeout)
	baseline := []rune(normalizeControlText(before))
	var confirmed *int
	var lastText string
	var stableSince time.Time
	for {
		if after, ok := read(); ok {
			after = normalizeControlText(after)
			now := time.Now()
			if stableSince.IsZero() || after != lastText {
				lastText, stableSince = after, now
			}
			if count, matched := confirmedTextPrefix(baseline, []rune(after), wanted); matched {
				confirmed = &count
				if count == len(wanted) && now.Sub(stableSince) >= quiet {
					return confirmed, protocol.GUITextSettled
				}
			} else {
				confirmed = nil
			}
		} else {
			stableSince = time.Time{}
			confirmed = nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return confirmed, protocol.GUITextPending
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
