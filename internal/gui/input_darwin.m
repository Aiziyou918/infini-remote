//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <time.h>
#include <unistd.h>
#include "desktop_darwin.h"

extern void irDarwinInputYield(uintptr_t handle, int state);

static const int64_t eventMarker = INT64_C(0x494E46494E495257);
static atomic_int monitorState;
static atomic_uint_fast64_t lastInput;
static atomic_bool movedPointer;
static CFMachPortRef eventTap;
static CFRunLoopSourceRef tapSource;
static uintptr_t yieldHandle;
static CGPoint initialPointer;
static NSRunningApplication *initialApp;
static id initialWindow;
static atomic_int activatedPID;

static uint64_t uptimeNanos(void) {
    return clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
}

int ir_input_permissions(void) {
    int bits = CGPreflightListenEventAccess() ? IR_LISTEN_PERMISSION : 0;
    if (CGPreflightPostEventAccess()) {
        bits |= IR_POST_PERMISSION;
    }
    return bits;
}

static const CGEventType inputTypes[] = {
    kCGEventLeftMouseDown, kCGEventLeftMouseUp, kCGEventRightMouseDown, kCGEventRightMouseUp,
    kCGEventOtherMouseDown, kCGEventOtherMouseUp, kCGEventMouseMoved, kCGEventLeftMouseDragged,
    kCGEventRightMouseDragged, kCGEventOtherMouseDragged, kCGEventScrollWheel, kCGEventKeyDown,
    kCGEventKeyUp, kCGEventFlagsChanged,
};

int ir_input_idle(void) {
    uint64_t last = atomic_load(&lastInput);
    if (last != 0 && uptimeNanos() - last < UINT64_C(2000000000)) {
        return 0;
    }
    for (size_t i = 0; i < sizeof(inputTypes)/sizeof(inputTypes[0]); i++) {
        if (CGEventSourceSecondsSinceLastEventType(kCGEventSourceStateHIDSystemState, inputTypes[i]) < 2) {
            return 0;
        }
    }
    for (CGMouseButton button = 0; button < 5; button++) {
        if (CGEventSourceButtonState(kCGEventSourceStateHIDSystemState, button)) {
            return 0;
        }
    }
    CGEventFlags flags = CGEventSourceFlagsState(kCGEventSourceStateHIDSystemState);
    return (flags & (kCGEventFlagMaskShift | kCGEventFlagMaskControl |
                     kCGEventFlagMaskAlternate | kCGEventFlagMaskCommand)) == 0;
}

static CGEventRef observeEvent(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void *context) {
    if (type == kCGEventTapDisabledByTimeout || type == kCGEventTapDisabledByUserInput) {
        if (atomic_exchange(&monitorState, IR_MONITOR_FAILED) == IR_MONITOR_ACTIVE && yieldHandle != 0) {
            irDarwinInputYield(yieldHandle, IR_MONITOR_FAILED);
        }
        return event;
    }
    if (CGEventGetIntegerValueField(event, kCGEventSourceUserData) == eventMarker &&
        CGEventGetIntegerValueField(event, kCGEventSourceUnixProcessID) == getpid()) {
        return event;
    }
    atomic_store(&lastInput, uptimeNanos());
    int active = IR_MONITOR_ACTIVE;
    if (atomic_compare_exchange_strong(&monitorState, &active, IR_MONITOR_HUMAN) && yieldHandle != 0) {
        irDarwinInputYield(yieldHandle, IR_MONITOR_HUMAN);
    }
    return event;
}

int ir_start_input_monitor(void) {
    __block BOOL started = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (eventTap != NULL) {
            return;
        }
        CGEventMask mask = 0;
        for (size_t i = 0; i < sizeof(inputTypes)/sizeof(inputTypes[0]); i++) {
            mask |= CGEventMaskBit(inputTypes[i]);
        }
        eventTap = CGEventTapCreate(kCGSessionEventTap, kCGHeadInsertEventTap, kCGEventTapOptionListenOnly,
                                    mask, observeEvent, NULL);
        if (eventTap == NULL) {
            return;
        }
        tapSource = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, eventTap, 0);
        if (tapSource == NULL) {
            CFRelease(eventTap);
            eventTap = NULL;
            return;
        }
        CFRunLoopAddSource(CFRunLoopGetMain(), tapSource, kCFRunLoopCommonModes);
        CGEventTapEnable(eventTap, true);
        atomic_store(&monitorState, IR_MONITOR_WAITING);
        started = YES;
    });
    return started;
}

static id focusedWindow(pid_t pid) {
    AXUIElementRef app = AXUIElementCreateApplication(pid);
    AXUIElementSetMessagingTimeout(app, 0.15f);
    CFTypeRef value = NULL;
    AXUIElementCopyAttributeValue(app, kAXFocusedWindowAttribute, &value);
    CFRelease(app);
    return CFBridgingRelease(value);
}

int ir_arm_input_monitor(uintptr_t handle) {
    __block BOOL armed = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (atomic_load(&monitorState) != IR_MONITOR_WAITING || !ir_input_idle() || !ir_usage_visible()) {
            return;
        }
        CGEventRef event = CGEventCreate(NULL);
        if (event == NULL) {
            return;
        }
        initialPointer = CGEventGetLocation(event);
        CFRelease(event);
        initialApp = NSWorkspace.sharedWorkspace.frontmostApplication;
        initialWindow = initialApp == nil ? nil : focusedWindow(initialApp.processIdentifier);
        if (!ir_input_idle()) {
            return;
        }
        atomic_store(&movedPointer, false);
        atomic_store(&activatedPID, 0);
        yieldHandle = handle;
        atomic_store(&monitorState, IR_MONITOR_ACTIVE);
        armed = YES;
    });
    return armed;
}

enum ir_monitor_state ir_get_monitor_state(void) {
    return atomic_load(&monitorState);
}

void ir_note_activation(int pid) {
    atomic_store(&activatedPID, pid);
}

enum ir_monitor_state ir_stop_input_monitor(int *focus_failed) {
    __block enum ir_monitor_state previous;
    __block BOOL restoreFailed = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        previous = atomic_exchange(&monitorState, IR_MONITOR_OFF);
        if (previous == IR_MONITOR_ACTIVE && ir_input_idle()) {
            pid_t active = NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier;
            if (initialApp != nil && active == atomic_load(&activatedPID)) {
                if (active != initialApp.processIdentifier) {
                    restoreFailed = ![initialApp activateWithOptions:0];
                }
                id focused = focusedWindow(initialApp.processIdentifier);
                if (!restoreFailed && initialWindow != nil &&
                    (focused == nil || !CFEqual((__bridge CFTypeRef)focused, (__bridge CFTypeRef)initialWindow)) &&
                    ir_input_idle()) {
                    restoreFailed = AXUIElementPerformAction((__bridge AXUIElementRef)initialWindow, kAXRaiseAction) != kAXErrorSuccess;
                }
            }
            if (atomic_load(&movedPointer) && ir_input_idle()) {
                CGWarpMouseCursorPosition(initialPointer);
            }
        } else if (previous == IR_MONITOR_ACTIVE) {
            previous = IR_MONITOR_HUMAN;
        }
        initialApp = nil;
        initialWindow = nil;
        yieldHandle = 0;
        if (tapSource != NULL) {
            CFRunLoopRemoveSource(CFRunLoopGetMain(), tapSource, kCFRunLoopCommonModes);
            CFRelease(tapSource);
            tapSource = NULL;
        }
        if (eventTap != NULL) {
            CFMachPortInvalidate(eventTap);
            CFRelease(eventTap);
            eventTap = NULL;
        }
    });
    *focus_failed = restoreFailed;
    return previous;
}

static CGEventSourceRef inputSource(void) {
    CGEventSourceRef source = CGEventSourceCreate(kCGEventSourceStatePrivate);
    if (source != NULL) {
        CGEventSourceSetUserData(source, eventMarker);
        CGEventSourceSetLocalEventsSuppressionInterval(source, 0);
        CGEventSourceSetLocalEventsFilterDuringSuppressionState(
            source, kCGEventFilterMaskPermitAllEvents, kCGEventSuppressionStateSuppressionInterval);
    }
    return source;
}

static BOOL postEvent(CGEventRef event) {
    if (event == NULL || ir_get_monitor_state() != IR_MONITOR_ACTIVE || !CGPreflightPostEventAccess()) {
        return NO;
    }
    CGEventPost(kCGSessionEventTap, event);
    return YES;
}

int ir_emit_mouse(enum ir_mouse_action action, int x, int y, int scroll) {
    CGEventSourceRef source = inputSource();
    if (source == NULL) {
        return 0;
    }
    CGPoint point = CGPointMake(x, y);
    int delivered = 0;
    if (action == IR_MOUSE_SCROLL || action == IR_MOUSE_MOVE) {
        CGEventRef event = action == IR_MOUSE_SCROLL ?
            CGEventCreateScrollWheelEvent(source, kCGScrollEventUnitPixel, 1, scroll) :
            CGEventCreateMouseEvent(source, kCGEventMouseMoved, point, kCGMouseButtonLeft);
        if (event != NULL) {
            CGEventSetLocation(event, point);
            delivered = postEvent(event);
            CFRelease(event);
        }
    } else {
        bool right = action == IR_MOUSE_RIGHT_CLICK;
        CGMouseButton button = right ? kCGMouseButtonRight : kCGMouseButtonLeft;
        int clicks = action == IR_MOUSE_DOUBLE_CLICK ? 2 : 1;
        for (int click = 1; click <= clicks; click++) {
            CGEventRef down = CGEventCreateMouseEvent(source, right ? kCGEventRightMouseDown : kCGEventLeftMouseDown, point, button);
            CGEventRef up = CGEventCreateMouseEvent(source, right ? kCGEventRightMouseUp : kCGEventLeftMouseUp, point, button);
            if (down != NULL && up != NULL) {
                CGEventSetIntegerValueField(down, kCGMouseEventClickState, click);
                CGEventSetIntegerValueField(up, kCGMouseEventClickState, click);
                if (postEvent(down)) {
                    // Release a button already pressed even if the person moved during the click.
                    CGEventPost(kCGSessionEventTap, up);
                    delivered++;
                }
            }
            if (down != NULL) CFRelease(down);
            if (up != NULL) CFRelease(up);
        }
        if (delivered != 0 && delivered != clicks) {
            delivered = -1;
        }
    }
    if (delivered != 0 && action != IR_MOUSE_SCROLL) {
        atomic_store(&movedPointer, true);
    }
    CFRelease(source);
    return delivered;
}

int ir_emit_key(uint16_t key, uint64_t flags, const uint16_t *text, size_t length) {
    CGEventSourceRef source = inputSource();
    if (source == NULL) {
        return 0;
    }
    CGEventRef down = CGEventCreateKeyboardEvent(source, key, true);
    CGEventRef up = CGEventCreateKeyboardEvent(source, key, false);
    BOOL posted = NO;
    if (down != NULL && up != NULL) {
        CGEventSetFlags(down, flags);
        CGEventSetFlags(up, flags);
        if (length != 0) {
            CGEventKeyboardSetUnicodeString(down, length, text);
            CGEventKeyboardSetUnicodeString(up, length, text);
        }
        if (postEvent(down)) {
            CGEventPost(kCGSessionEventTap, up);
            posted = YES;
        }
    }
    if (down != NULL) CFRelease(down);
    if (up != NULL) CFRelease(up);
    CFRelease(source);
    return posted;
}
