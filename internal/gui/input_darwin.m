//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#import <Carbon/Carbon.h>
#import <IOKit/pwr_mgt/IOPMLib.h>
#include <math.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <time.h>
#include <unistd.h>
#include "desktop_darwin.h"

extern void irDarwinInputYield(uintptr_t handle, int state);

static const int64_t eventMarker = INT64_C(0x494E46494E495257);
static atomic_int monitorState;
static atomic_uint_fast64_t monitorGeneration;
static atomic_uint_fast64_t lastInput;
static atomic_bool movedPointer;
static CFMachPortRef eventTap;
static CFRunLoopSourceRef tapSource;
static uintptr_t yieldHandle;
static CGPoint initialPointer;
static NSRunningApplication *initialApp;
static id initialWindow;
static NSArray *initialWindowOrder;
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

int ir_input_idle_for(double seconds) {
    uint64_t last = atomic_load(&lastInput);
    if (last != 0 && (double)(uptimeNanos() - last) < seconds * NSEC_PER_SEC) {
        return 0;
    }
    // Physical HID activity belongs to the person at the Mac. Only the
    // virtual login's own keyboard and pointer should block its worker.
    CGEventSourceStateID source = ir_desktop_is_isolated() ?
        kCGEventSourceStateCombinedSessionState : kCGEventSourceStateHIDSystemState;
    for (size_t i = 0; i < sizeof(inputTypes)/sizeof(inputTypes[0]); i++) {
        if (CGEventSourceSecondsSinceLastEventType(source, inputTypes[i]) < seconds) {
            return 0;
        }
    }
    for (CGMouseButton button = 0; button < 5; button++) {
        if (CGEventSourceButtonState(source, button)) {
            return 0;
        }
    }
    CGEventFlags flags = CGEventSourceFlagsState(source);
    return (flags & (kCGEventFlagMaskShift | kCGEventFlagMaskControl |
                     kCGEventFlagMaskAlternate | kCGEventFlagMaskCommand)) == 0;
}

int ir_input_idle(void) { return ir_input_idle_for(2); }

int ir_secure_input_enabled(void) { return IsSecureEventInputEnabled(); }

int ir_foreground_keeps_display_awake(void) {
    @autoreleasepool {
        pid_t foreground = ir_frontmost_pid();
        if (foreground <= 0) return 0;
        CFDictionaryRef byProcess = NULL;
        if (IOPMCopyAssertionsByProcess(&byProcess) != kIOReturnSuccess || byProcess == NULL) return 0;
        NSDictionary *groups = CFBridgingRelease(byProcess);
        NSArray *assertions = groups[@(foreground)] ?: groups[[@(foreground) stringValue]];
        for (NSDictionary *assertion in assertions) {
            NSString *type = assertion[(__bridge NSString *)kIOPMAssertionTypeKey];
            if ([assertion[(__bridge NSString *)kIOPMAssertionLevelKey] intValue] == kIOPMAssertionLevelOn &&
                ([type isEqualToString:(__bridge NSString *)kIOPMAssertionTypePreventUserIdleDisplaySleep] ||
                 [type isEqualToString:(__bridge NSString *)kIOPMAssertionTypeNoDisplaySleep])) return 1;
        }
        return 0;
    }
}

// Accessibility can activate a local button without a physical input event.
// Fence native posting immediately, before Go tears down the lease.
int ir_interrupt_input(void) {
    int state = atomic_load(&monitorState);
    while (state == IR_MONITOR_ACTIVE || state == IR_MONITOR_RESTORING) {
        if (atomic_compare_exchange_strong(&monitorState, &state, IR_MONITOR_HUMAN)) return 1;
    }
    return 0;
}

static CGEventRef observeEvent(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void *context) {
    if (type == kCGEventTapDisabledByTimeout || type == kCGEventTapDisabledByUserInput) {
        int previous = atomic_exchange(&monitorState, IR_MONITOR_FAILED);
        if ((previous == IR_MONITOR_ACTIVE || previous == IR_MONITOR_RESTORING) && yieldHandle != 0) {
            irDarwinInputYield(yieldHandle, IR_MONITOR_FAILED);
        }
        return event;
    }
    if (CGEventGetIntegerValueField(event, kCGEventSourceUserData) == eventMarker &&
        CGEventGetIntegerValueField(event, kCGEventSourceUnixProcessID) == getpid()) {
        return event;
    }
    atomic_store(&lastInput, uptimeNanos());
    if (ir_interrupt_input() && yieldHandle != 0) irDarwinInputYield(yieldHandle, IR_MONITOR_HUMAN);
    return event;
}

int ir_start_input_monitor(void) {
    __block BOOL started = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (eventTap != NULL || !ir_desktop_session_active()) {
            return;
        }
        atomic_store(&monitorGeneration, ir_desktop_generation());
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
    __block pid_t original = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (ir_get_monitor_state() != IR_MONITOR_WAITING || !ir_input_idle() || !ir_usage_visible()) {
            return;
        }
        CGEventRef event = CGEventCreate(NULL);
        if (event == NULL) {
            return;
        }
        initialPointer = CGEventGetLocation(event);
        CFRelease(event);
        initialApp = ir_desktop_is_isolated() ? nil : NSWorkspace.sharedWorkspace.frontmostApplication;
        original = initialApp.processIdentifier;
        initialWindow = original <= 0 ? nil : focusedWindow(original);
        if (!ir_input_idle()) {
            return;
        }
        atomic_store(&movedPointer, false);
        atomic_store(&activatedPID, 0);
        yieldHandle = handle;
        atomic_store(&monitorState, IR_MONITOR_ACTIVE);
        armed = YES;
    });
    if (armed && original > 0) initialWindowOrder = ir_ordered_ax_windows(original);
    return armed;
}

enum ir_monitor_state ir_get_monitor_state(void) {
    enum ir_monitor_state state = atomic_load(&monitorState);
    if ((state == IR_MONITOR_WAITING || state == IR_MONITOR_ACTIVE || state == IR_MONITOR_RESTORING) &&
        (atomic_load(&monitorGeneration) != ir_desktop_generation() ||
         !ir_desktop_session_active() || ir_secure_input_enabled())) return IR_MONITOR_FAILED;
    return state;
}

void ir_note_activation(int pid) {
    atomic_store(&activatedPID, pid);
}

static BOOL inputStillQuiet(void) {
    return ir_get_monitor_state() == IR_MONITOR_RESTORING && ir_input_idle();
}

static BOOL restoreWindowOrder(pid_t pid, NSArray *initial) {
    if (initial.count == 0) return YES;
    NSArray *current = ir_ordered_ax_windows(pid);
    NSMutableArray *surviving = [NSMutableArray array];
    for (id window in initial) {
        if ([current containsObject:window]) [surviving addObject:window];
    }
    if (surviving.count == 0 || [[current subarrayWithRange:NSMakeRange(0, surviving.count)] isEqual:surviving]) return YES;
    for (id window in surviving.reverseObjectEnumerator) {
        if (!inputStillQuiet() || ir_frontmost_pid() != pid ||
            AXUIElementPerformAction((__bridge AXUIElementRef)window, kAXRaiseAction) != kAXErrorSuccess) return NO;
    }
    for (int attempt = 0; attempt < 5 && inputStillQuiet() && ir_frontmost_pid() == pid; attempt++) {
        current = ir_ordered_ax_windows(pid);
        if (current.count >= surviving.count && [[current subarrayWithRange:NSMakeRange(0, surviving.count)] isEqual:surviving]) return YES;
        usleep(15000);
    }
    return NO;
}

static BOOL restoreInputFocus(pid_t original, id window, NSArray *order, pid_t activated) {
    pid_t front = ir_frontmost_pid();
    // An unrelated app may already have taken focus. Leave it alone.
    if (front != original && front != activated) return NO;
    if (!inputStillQuiet()) return NO;
    if (front != original && !ir_activate_input_app(original, IR_MONITOR_RESTORING)) return NO;
    for (int attempt = 0; attempt < 10 && inputStillQuiet(); attempt++) {
        if (ir_frontmost_pid() == original) break;
        usleep(15000);
    }
    if (!inputStillQuiet() || ir_frontmost_pid() != original) return NO;
    BOOL orderRestored = restoreWindowOrder(original, order);
    if (!inputStillQuiet() || ir_frontmost_pid() != original) return NO;
    if (window == nil) return orderRestored;
    id focused = focusedWindow(original);
    if (focused != nil && CFEqual((__bridge CFTypeRef)focused, (__bridge CFTypeRef)window)) return orderRestored;
    if (!inputStillQuiet() || ir_frontmost_pid() != original ||
        AXUIElementPerformAction((__bridge AXUIElementRef)window, kAXRaiseAction) != kAXErrorSuccess) return NO;
    for (int attempt = 0; attempt < 10 && inputStillQuiet(); attempt++) {
        if (ir_frontmost_pid() != original) return NO;
        focused = focusedWindow(original);
        if (focused != nil && CFEqual((__bridge CFTypeRef)focused, (__bridge CFTypeRef)window)) return orderRestored;
        usleep(15000);
    }
    return NO;
}

enum ir_monitor_state ir_stop_input_monitor(int *focus_failed) {
    int active = IR_MONITOR_ACTIVE;
    atomic_compare_exchange_strong(&monitorState, &active, IR_MONITOR_RESTORING);
    __block enum ir_monitor_state previous;
    __block pid_t original = 0;
    __block id window = nil;
    dispatch_sync(dispatch_get_main_queue(), ^{
        original = initialApp == nil ? 0 : initialApp.processIdentifier;
        window = initialWindow;
    });
    pid_t activated = atomic_load(&activatedPID);
    BOOL restoreFailed = !ir_desktop_is_isolated() && original > 0 && activated > 0 && inputStillQuiet() &&
                         !restoreInputFocus(original, window, initialWindowOrder, activated);
    dispatch_sync(dispatch_get_main_queue(), ^{
        previous = atomic_exchange(&monitorState, IR_MONITOR_OFF);
        if (previous == IR_MONITOR_RESTORING && (atomic_load(&monitorGeneration) != ir_desktop_generation() ||
            !ir_desktop_session_active() || ir_secure_input_enabled())) {
            previous = IR_MONITOR_FAILED;
        } else if (previous == IR_MONITOR_RESTORING && !ir_desktop_is_isolated()) {
            // Never warp the system cursor from a separate login.
            if (!ir_input_idle()) {
                previous = IR_MONITOR_HUMAN;
            } else if (atomic_load(&movedPointer)) {
                CGWarpMouseCursorPosition(initialPointer);
            }
        }
        initialApp = nil;
        initialWindow = nil;
        initialWindowOrder = nil;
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

// Pair a down event even if a human intervened, but only in the same login.
static void postRelease(CGEventRef event) {
    if (ir_desktop_session_active() && atomic_load(&monitorGeneration) == ir_desktop_generation()) {
        CGEventPost(kCGSessionEventTap, event);
    }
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
            CGEventCreateScrollWheelEvent(source, kCGScrollEventUnitLine, 1, scroll) :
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
                    postRelease(up);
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

int ir_pointer_at(int x, int y) {
    CGEventRef event = CGEventCreate(NULL);
    if (event == NULL) return 0;
    CGPoint pointer = CGEventGetLocation(event);
    CFRelease(event);
    return fabs(pointer.x - x) <= 1 && fabs(pointer.y - y) <= 1;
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
            postRelease(up);
            posted = YES;
        }
    }
    if (down != NULL) CFRelease(down);
    if (up != NULL) CFRelease(up);
    CFRelease(source);
    return posted;
}
