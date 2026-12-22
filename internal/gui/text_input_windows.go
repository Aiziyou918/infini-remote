//go:build windows

package gui

import (
	"errors"
	"slices"
	"strings"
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
	textReadbackTimeout     = 2500 * time.Millisecond
	textReadbackQuiet       = 300 * time.Millisecond
	textNewlineAckTimeout   = 350 * time.Millisecond
	textResumeHint          = "Re-observe the current control value before resuming. Readback counts describe an observation, and pending input may still reach the control."
	textLongInputResumeHint = "Re-observe the current control value before resuming, or prefer the set_text control action for long text."
)

var (
	errTextLeaseLimit         = errors.New("the input lease reached its text time limit")
	errTextReadbackChanged    = errors.New("the control value stopped matching the submitted text")
	errTextNewlineUnconfirmed = errors.New("the target control did not confirm the newline")
)

const (
	textASCII = iota
	textUnicode
	textNewline
)

func textInputClass(r rune) int {
	if r == '\n' {
		return textNewline
	}
	if r < 128 {
		return textASCII
	}
	return textUnicode
}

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
	var newlineAsKey bool
	sendBatch := func(units []uint16) (int, error) { return sendUnicodeBatch(units, newlineAsKey) }
	editor := focusedWindowIn(target)
	multiline := writableMultilineEdit(editor)
	if containsTextNewline(text) && !multiline {
		return multilineTypeUnavailable()
	}
	// UIA can return a truncated value for long native multiline Edit controls.
	// Use the same bounded readback as for Enter, including single-line chunks.
	if multiline && (containsTextNewline(text) || strings.EqualFold(getClassName(editor), "Edit")) {
		// Classic Edit already handles the Unicode carriage return. RichEdit
		// and other verified editors receive an Enter key instead.
		newlineAsKey = !strings.EqualFold(getClassName(editor), "Edit")
		checkInput := guard
		guard = func() error {
			if err := checkInput(); err != nil {
				return err
			}
			if focusedWindowIn(target) != editor || !writableMultilineEdit(editor) {
				return protocol.StaleGUIRefError("keyboard focus did not stay on the verified multiline editor", nil)
			}
			return nil
		}
		if !newlineAsKey {
			// UI Automation can omit a trailing line break from classic Edit's
			// value. Read the native text to confirm Enter before the next line.
			buf := make([]uint16, maxTextReadback+1)
			return typeDesktopTextWithSender(want, expires, progress, guard, func() (string, bool) {
				return readNativeEditText(editor, buf)
			}, sendBatch)
		}
	}
	var err error
	withFocusedTextReader(target, func(read func() (string, bool)) {
		err = typeDesktopTextWithSender(want, expires, progress, guard, read, sendBatch)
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
	want = []rune(normalizeControlText(string(want)))
	progress.verification = protocol.GUITextUnavailable
	var before string
	known := false
	if read != nil {
		before, known = read()
	}
	if !known && slices.Contains(want, '\n') {
		if progress.release != nil {
			progress.release()
		}
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			"multiline keyboard input requires a readable editor", "Use the set_text control action.", nil)
	}
	if !known && len(want) > textMaxUnreadableRunes {
		if progress.release != nil {
			progress.release()
		}
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			"long keyboard input requires a readable target control", textLongInputResumeHint,
			map[string]any{"text_runes_requested": len(want), "text_verification": progress.verification})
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
	// A slow consumer can advance by only one character per Windows timer
	// tick (~16 ms). Bound outstanding input by the time left to drain it.
	inFlightLimit := textMaxInFlightRunes
	if known {
		inFlightLimit = min(inFlightLimit, max(1, int(drainBudget/(20*time.Millisecond))))
	}
	batchLimit := min(8, inFlightLimit)

	perUnitDelay := 3 * time.Millisecond
	if known {
		perUnitDelay = 2 * time.Millisecond
	}
	readConfirmed := func(injected int) (count int, trackable, partialPair bool) {
		after, ok := read()
		if !ok {
			return 0, false, false
		}
		afterRunes := []rune(normalizeControlText(after))
		if slices.Equal(baseline, afterRunes) {
			return 0, true, false
		}
		count, trackable = confirmedTextPrefix(baseline, afterRunes, want[:injected])
		return count, trackable, !trackable && slices.Contains(afterRunes, '\uFFFD')
	}

	lastConfirmed, previousClass := 0, -1
	newlineAfter := -1
	startedAt := time.Now()
	unitsSubmitted := 0
	var sendErr error
	waitForReadback := func(maxInFlight int, deadline time.Time) error {
		pairRetries := 2
		for {
			if err := guard(); err != nil {
				return err
			}
			count, trackable, partialPair := readConfirmed(progress.injected)
			// A native Edit can answer WM_GETTEXT between the two UTF-16
			// messages of one non-BMP character. Never confirm a replacement
			// character or inject more input while that read is ambiguous.
			if partialPair && pairRetries > 0 && time.Until(deadline) > 8*time.Millisecond &&
				slices.ContainsFunc(want[lastConfirmed:progress.injected], func(r rune) bool { return r > 0xffff }) {
				pairRetries--
				time.Sleep(8 * time.Millisecond)
				continue
			}
			if !trackable || count < lastConfirmed {
				return errTextReadbackChanged
			}
			lastConfirmed = count
			if progress.injected-lastConfirmed <= maxInFlight {
				return nil
			}
			if !time.Now().Before(deadline) {
				return errTextLeaseLimit
			}
			time.Sleep(min(8*time.Millisecond, time.Until(deadline)))
		}
	}
	for progress.injected < len(want) {
		start := progress.injected
		class := textInputClass(want[start])
		end := start + 1
		for class != textNewline && end < min(len(want), start+batchLimit) && textInputClass(want[end]) == class {
			end++
		}
		if known && start > 0 {
			maxInFlight := inFlightLimit - (end - start)
			// Separate ASCII, non-ASCII, and newlines by an application readback.
			// Some input methods deliver those groups through different paths.
			if class != previousClass || class == textNewline {
				maxInFlight = 0
			}
			if start-lastConfirmed > maxInFlight {
				if sendErr = waitForReadback(maxInFlight, injectDeadline); sendErr != nil {
					break
				}
			}
		}
		if !time.Now().Before(injectDeadline) {
			sendErr = errTextLeaseLimit
			break
		}
		if sendErr = guard(); sendErr != nil {
			break
		}
		units := utf16.Encode(want[start:end])
		delivered, err := sendBatch(units)
		unitsSubmitted += delivered
		progress.injected += completedTextRunes(units[:delivered])
		previousClass = class
		if err != nil {
			sendErr = err
			break
		}
		if delivered != len(units) {
			sendErr = protocol.OutcomeUnknownError("Windows did not accept every event in the text batch", nil)
			break
		}
		if class == textNewline {
			deadline := time.Now().Add(textNewlineAckTimeout)
			if drainDeadline.Before(deadline) {
				deadline = drainDeadline
			}
			if err := waitForReadback(0, deadline); err != nil {
				newlineAfter = start
				if errors.Is(err, errTextLeaseLimit) || errors.Is(err, errTextReadbackChanged) {
					sendErr = errTextNewlineUnconfirmed
				} else {
					sendErr = err
				}
				break
			}
		}
		if progress.injected < len(want) {
			nextBatch := startedAt.Add(time.Duration(unitsSubmitted) * perUnitDelay)
			time.Sleep(time.Until(nextBatch))
		}
	}

	readbackChanged := errors.Is(sendErr, errTextReadbackChanged)
	if progress.injected > 0 && (sendErr == nil || errors.Is(sendErr, errTextLeaseLimit) || readbackChanged) {
		// Wait for already queued keystrokes to land in the target control before
		// restoring foreground focus, preventing dropped characters or cross-window leaks.
		if known && !readbackChanged {
			if err := waitForReadback(0, drainDeadline); err != nil {
				readbackChanged = errors.Is(err, errTextReadbackChanged)
				if !errors.Is(err, errTextLeaseLimit) {
					sendErr = err
				}
			}
		}
		if !known || readbackChanged {
			// Stop sending immediately on a divergence. Give only the input
			// already submitted a bounded chance to finish before restoring focus.
			if err := waitWhileLeased(guard, min(drainBudget, max(0, time.Until(drainDeadline)))); err != nil {
				sendErr = err
			}
		}
	}
	if progress.release != nil {
		progress.release()
	}
	if known && progress.injected > 0 {
		timeout := textReadbackTimeout
		if newlineAfter >= 0 {
			timeout = textReadbackQuiet
		}
		progress.confirmed, progress.verification = confirmTypedText(read, before, want[:progress.injected], timeout, textReadbackQuiet)
	}
	if sendErr == nil && progress.verification != protocol.GUITextPending {
		return nil
	}
	if progress.injected == 0 {
		if errors.Is(sendErr, errTextLeaseLimit) {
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
	if readbackChanged {
		details["text_runes_last_matching"] = lastConfirmed
	}
	if newlineAfter >= 0 {
		details["newline_after_runes"] = newlineAfter
		details["text_runes_last_matching"] = lastConfirmed
	}
	if sendErr != nil {
		cause := sendErr
		hint := textResumeHint
		if errors.Is(sendErr, errTextLeaseLimit) {
			cause = protocol.StaleGUIRefError(errTextLeaseLimit.Error(), nil)
			hint = textLongInputResumeHint
		} else if errors.Is(sendErr, errTextReadbackChanged) {
			cause = protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectApplied, errTextReadbackChanged.Error(), hint, nil)
		} else if errors.Is(sendErr, errTextNewlineUnconfirmed) {
			hint = textResumeHint + " Use set_text if the editor does not accept keyboard newlines."
			cause = protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectApplied, errTextNewlineUnconfirmed.Error(), hint, nil)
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
	// An insertion can share its prefix with the text after the caret. Consider
	// every insertion boundary consistent with the unchanged prefix and suffix.
	if added := len(after) - len(before); added > 0 && added <= len(wanted) {
		start := len(before)
		for start > 0 && before[start-1] == after[start+added-1] {
			start--
		}
		if start <= prefix && strings.Contains(string(after[start:prefix+added]), string(wanted[:added])) {
			return added, true
		}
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
				units := 0
				for _, r := range result {
					units += utf16.RuneLen(r)
				}
				return result, ok && units < maxTextReadback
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
