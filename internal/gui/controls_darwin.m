//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#include <math.h>
#include <stdbool.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "desktop_darwin.h"

static id axRead(AXUIElementRef element, CFStringRef attribute) {
    CFTypeRef value = NULL;
    if (AXUIElementCopyAttributeValue(element, attribute, &value) != kAXErrorSuccess) {
        return nil;
    }
    return CFBridgingRelease(value);
}

static NSString *textValue(id value) {
    return [value isKindOfClass:NSString.class] ? value : @"";
}

static NSArray *axArray(AXUIElementRef element, CFStringRef attribute) {
    id value = axRead(element, attribute);
    return [value isKindOfClass:NSArray.class] ? value : nil;
}

static BOOL axUnbox(id value, AXValueType type, void *output) {
    CFTypeRef ref = (__bridge CFTypeRef)value;
    return ref != NULL && CFGetTypeID(ref) == AXValueGetTypeID() && AXValueGetValue((AXValueRef)ref, type, output);
}

static BOOL axFrame(AXUIElementRef element, CGRect *frame) {
    id position = axRead(element, kAXPositionAttribute);
    id size = axRead(element, kAXSizeAttribute);
    if (position == nil || size == nil) {
        return NO;
    }
    return axUnbox(position, kAXValueCGPointType, &frame->origin) &&
           axUnbox(size, kAXValueCGSizeType, &frame->size);
}

static BOOL axSettable(AXUIElementRef element, CFStringRef attribute) {
    Boolean settable = false;
    return AXUIElementIsAttributeSettable(element, attribute, &settable) == kAXErrorSuccess && settable;
}

static CGRect targetFrame(struct ir_target_window target) {
    return CGRectMake(target.x, target.y, target.width, target.height);
}

static BOOL framesMatch(CGRect left, CGRect right) {
    return fabs(CGRectGetMinX(left)-CGRectGetMinX(right)) <= 2 &&
           fabs(CGRectGetMinY(left)-CGRectGetMinY(right)) <= 2 &&
           fabs(CGRectGetMaxX(left)-CGRectGetMaxX(right)) <= 2 &&
           fabs(CGRectGetMaxY(left)-CGRectGetMaxY(right)) <= 2;
}

static BOOL windowFrame(NSDictionary *window, CGRect *frame) {
    NSDictionary *bounds = window[(__bridge NSString *)kCGWindowBounds];
    return bounds != nil && CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)bounds, frame);
}

static BOOL windowOwnedByTarget(NSDictionary *window, struct ir_target_window target) {
    return [window[(__bridge NSString *)kCGWindowNumber] unsignedIntValue] == target.id &&
           [window[(__bridge NSString *)kCGWindowOwnerPID] intValue] == target.pid &&
           [window[(__bridge NSString *)kCGWindowLayer] intValue] == 0;
}

static BOOL windowMatches(NSDictionary *window, struct ir_target_window target) {
    CGRect bounds;
    return windowOwnedByTarget(window, target) && windowFrame(window, &bounds) && framesMatch(bounds, targetFrame(target));
}

static NSDictionary *currentWindow(struct ir_target_window target) {
    if (target.id == 0 || target.pid <= 0 || target.pid == getpid()) {
        return nil;
    }
    NSArray *windows = CFBridgingRelease(CGWindowListCopyWindowInfo(kCGWindowListOptionIncludingWindow, target.id));
    return windows.firstObject;
}

static NSArray<NSDictionary *> *desktopWindows(void) {
    return CFBridgingRelease(CGWindowListCopyWindowInfo(
        kCGWindowListOptionAll | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
}

int ir_window_valid(struct ir_target_window target) {
    @autoreleasepool {
        NSDictionary *window = currentWindow(target);
        return [window[(__bridge NSString *)kCGWindowIsOnscreen] boolValue] && windowMatches(window, target);
    }
}

// A local outline follows moves and resizes. Actions still require the
// original snapshot geometry in ir_window_valid.
CGRect ir_visible_window_bounds(uint32_t window_id, int pid) {
    struct ir_target_window target = {.id = window_id, .pid = pid};
    NSDictionary *window = currentWindow(target);
    CGRect frame;
    if (!windowOwnedByTarget(window, target) || ![window[(__bridge NSString *)kCGWindowIsOnscreen] boolValue] ||
        [window[(__bridge NSString *)kCGWindowAlpha] doubleValue] <= 0.01 || !windowFrame(window, &frame))
        return CGRectNull;
    return frame;
}

static NSDictionary *normalWindowAt(int x, int y) {
    @autoreleasepool {
        NSArray *windows = CFBridgingRelease(CGWindowListCopyWindowInfo(
            kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
        for (NSDictionary *window in windows) {
            if ([window[(__bridge NSString *)kCGWindowOwnerPID] intValue] == getpid() ||
                [window[(__bridge NSString *)kCGWindowLayer] intValue] != 0 ||
                [window[(__bridge NSString *)kCGWindowAlpha] doubleValue] <= 0.01) {
                continue;
            }
            CGRect bounds;
            if (windowFrame(window, &bounds) && CGRectContainsPoint(bounds, CGPointMake(x, y))) {
                return window;
            }
        }
        return nil;
    }
}

int ir_ax_trusted(void) {
    return AXIsProcessTrusted();
}

static id axApplication(int pid) {
    AXUIElementRef application = AXUIElementCreateApplication(pid);
    AXUIElementSetMessagingTimeout(application, 0.15f);
    return CFBridgingRelease(application);
}

static BOOL axWindowMatches(AXUIElementRef element, struct ir_target_window target, NSString *title) {
    CGRect frame;
    return title != nil && (title.length == 0 || [textValue(axRead(element, kAXTitleAttribute)) isEqualToString:title]) &&
           axFrame(element, &frame) && framesMatch(frame, targetFrame(target));
}

static id windowElementAt(struct ir_target_window target, const char *title, int x, int y) {
    @autoreleasepool {
        if (!windowMatches(normalWindowAt(x, y), target)) {
            return nil;
        }
        // WindowServer lists bounding rectangles for click-through system overlays.
        // Require the Accessibility hit to resolve to the same window as well.
        AXUIElementRef system = AXUIElementCreateSystemWide();
        AXUIElementSetMessagingTimeout(system, 0.15f);
        AXUIElementRef found = NULL;
        AXError result = AXUIElementCopyElementAtPosition(system, x, y, &found);
        CFRelease(system);
        if (result != kAXErrorSuccess || found == NULL) {
            if (found != NULL) CFRelease(found);
            return nil;
        }
        id item = CFBridgingRelease(found);
        pid_t pid = 0;
        AXUIElementGetPid(found, &pid);
        BOOL matches = NO;
        if (pid == target.pid) {
            NSString *name = [NSString stringWithUTF8String:title];
            id window = axRead(found, kAXWindowAttribute);
            if (window != nil && CFGetTypeID((__bridge CFTypeRef)window) == AXUIElementGetTypeID()) {
                matches = axWindowMatches((__bridge AXUIElementRef)window, target, name);
            } else if ([textValue(axRead(found, kAXRoleAttribute)) isEqualToString:(__bridge NSString *)kAXWindowRole]) {
                matches = axWindowMatches(found, target, name);
            }
        }
        return matches ? item : nil;
    }
}

int ir_window_at(struct ir_target_window target, const char *title, int x, int y) {
    @autoreleasepool {
        if (target.id == 0) {
            CGDirectDisplayID display;
            uint32_t count = 0;
            return CGGetDisplaysWithPoint(CGPointMake(x, y), 1, &display, &count) == kCGErrorSuccess &&
                   count > 0 && normalWindowAt(x, y) == nil;
        }
        return windowElementAt(target, title, x, y) != nil;
    }
}

static id axWindowFromInfo(NSDictionary *current, struct ir_target_window target, NSString *title,
                           BOOL allowMinimized) {
    BOOL visible = [current[(__bridge NSString *)kCGWindowIsOnscreen] boolValue];
    if (current == nil || (visible ? !windowMatches(current, target) :
                          (!allowMinimized || !windowOwnedByTarget(current, target)))) {
        return nil;
    }
    id application = axApplication(target.pid);
    NSArray *windows = axArray((__bridge AXUIElementRef)application, kAXWindowsAttribute);
    id match = nil;
    for (id window in windows) {
        AXUIElementRef element = (__bridge AXUIElementRef)window;
        if (!axWindowMatches(element, target, title) ||
            (!visible && ![axRead(element, kAXMinimizedAttribute) boolValue])) {
            continue;
        }
        if (match != nil) {
            return nil;
        }
        match = window;
    }
    return match;
}

static id axWindow(struct ir_target_window target, NSString *title, BOOL allowMinimized) {
    NSDictionary *current = currentWindow(target);
    if (current == nil && allowMinimized && target.id != 0 && target.pid > 0 && target.pid != getpid()) {
        // IncludingWindow can omit minimized windows from the WindowServer list.
        for (NSDictionary *info in desktopWindows()) {
            if (windowOwnedByTarget(info, target)) {
                current = info;
                break;
            }
        }
    }
    return axWindowFromInfo(current, target, title, allowMinimized);
}

NSArray *ir_ordered_ax_windows(int pid) {
    @autoreleasepool {
        id application = axApplication(pid);
        NSArray *accessible = axArray((__bridge AXUIElementRef)application, kAXWindowsAttribute);
        if (accessible.count == 0) return @[];
        NSArray<NSDictionary *> *visible = CFBridgingRelease(CGWindowListCopyWindowInfo(
            kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
        // Read each AX frame once per ordering pass, including failed reads.
        NSMutableArray<NSValue *> *frames = [NSMutableArray arrayWithCapacity:accessible.count];
        for (id window in accessible) {
            CGRect frame;
            if (!axFrame((__bridge AXUIElementRef)window, &frame)) frame = CGRectNull;
            [frames addObject:[NSValue valueWithRect:frame]];
        }
        NSMutableArray *ordered = [NSMutableArray array];
        for (NSDictionary *info in visible) {
            if ([info[(__bridge NSString *)kCGWindowOwnerPID] intValue] != pid ||
                [info[(__bridge NSString *)kCGWindowLayer] intValue] != 0) continue;
            CGRect frame;
            if (!windowFrame(info, &frame)) continue;
            id match = nil;
            for (NSUInteger i = 0; i < accessible.count; i++) {
                CGRect candidate = frames[i].rectValue;
                if (CGRectIsNull(candidate) || !framesMatch(frame, candidate)) continue;
                if (match != nil) {
                    match = nil;
                    break;
                }
                match = accessible[i];
            }
            if (match != nil && ![ordered containsObject:match]) [ordered addObject:match];
            if (ordered.count == 8) break;
        }
        return ordered;
    }
}

int ir_window_minimized(struct ir_target_window target, const char *title) {
    @autoreleasepool {
        if (!AXIsProcessTrusted()) {
            return 0;
        }
        id window = axWindow(target, [NSString stringWithUTF8String:title], YES);
        return window != nil && [axRead((__bridge AXUIElementRef)window, kAXMinimizedAttribute) boolValue];
    }
}

int ir_find_minimized_window(const char *title, int exact_only, struct ir_capture_result *capture) {
    @autoreleasepool {
        if (!AXIsProcessTrusted()) return 0;
        NSString *query = [NSString stringWithUTF8String:title];
        NSString *selectedTitle = nil;
        struct ir_target_window selected = {0};
        int selectedRank = 0;
        for (NSDictionary *info in desktopWindows()) {
            if ([info[(__bridge NSString *)kCGWindowIsOnscreen] boolValue] ||
                [info[(__bridge NSString *)kCGWindowLayer] intValue] != 0) continue;
            NSString *name = textValue(info[(__bridge NSString *)kCGWindowName]);
            if (name.length == 0) continue;
            BOOL exact = [name caseInsensitiveCompare:query] == NSOrderedSame;
            if (!exact && (exact_only || [name rangeOfString:query options:NSCaseInsensitiveSearch].location == NSNotFound)) {
                continue;
            }
            int rank = exact ? 2 : 1;
            if (rank < selectedRank) continue;
            CGRect frame;
            if (!windowFrame(info, &frame) || CGRectIsEmpty(frame)) continue;
            frame = CGRectIntegral(frame);
            struct ir_target_window target = {
                .id = [info[(__bridge NSString *)kCGWindowNumber] unsignedIntValue],
                .pid = [info[(__bridge NSString *)kCGWindowOwnerPID] intValue],
                .x = (int)frame.origin.x, .y = (int)frame.origin.y,
                .width = (int)frame.size.width, .height = (int)frame.size.height,
            };
            if (target.id == 0 || target.pid <= 0 || target.pid == getpid() ||
                axWindowFromInfo(info, target, name, YES) == nil) continue;
            selectedTitle = rank == selectedRank ? nil : name;
            selected = target;
            selectedRank = rank;
        }
        if (selectedTitle == nil) return 0;
        *capture = (struct ir_capture_result){
            .status = IR_CAPTURE_OK, .window_id = selected.id, .window_pid = selected.pid,
            .window_x = selected.x, .window_y = selected.y, .window_width = selected.width,
            .window_height = selected.height, .window_minimized = 1,
            .title = strdup(selectedTitle.UTF8String),
        };
        return 1;
    }
}

int ir_frontmost_pid(void) {
    __block pid_t pid = 0;
    void (^read)(void) = ^{ pid = NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier; };
    if (NSThread.isMainThread) read();
    else dispatch_sync(dispatch_get_main_queue(), read);
    return pid;
}

int ir_activate_input_app(int pid, enum ir_monitor_state required_state) {
    @autoreleasepool {
        if (ir_get_monitor_state() != required_state) return 0;
        if (ir_frontmost_pid() == pid) return 1;
        id application = axApplication(pid);
        if (ir_get_monitor_state() != required_state) return 0;
        if (AXUIElementSetAttributeValue((__bridge AXUIElementRef)application, kAXFrontmostAttribute, kCFBooleanTrue) == kAXErrorSuccess) {
            return 1;
        }
        __block BOOL accepted = NO;
        dispatch_sync(dispatch_get_main_queue(), ^{
            if (ir_get_monitor_state() == required_state) {
                NSRunningApplication *app = [NSRunningApplication runningApplicationWithProcessIdentifier:pid];
                accepted = [app activateWithOptions:0];
            }
        });
        return accepted;
    }
}

int ir_keyboard_target(struct ir_target_window target, const char *title) {
    @autoreleasepool {
        if (ir_frontmost_pid() != target.pid || !ir_window_valid(target)) {
            return 0;
        }
        id application = axApplication(target.pid);
        id focused = axRead((__bridge AXUIElementRef)application, kAXFocusedWindowAttribute);
        return focused != nil && axWindowMatches((__bridge AXUIElementRef)focused, target, [NSString stringWithUTF8String:title]);
    }
}

enum ir_action_status ir_focus_target(struct ir_target_window target, const char *title) {
    @autoreleasepool {
        id item = axWindow(target, [NSString stringWithUTF8String:title], NO);
        if (item == nil) {
            return IR_ACTION_STALE;
        }
        if (ir_get_monitor_state() != IR_MONITOR_ACTIVE) {
            return IR_ACTION_BUSY;
        }
        ir_note_activation(target.pid);
        if (!ir_activate_input_app(target.pid, IR_MONITOR_ACTIVE)) {
            return IR_ACTION_UNVERIFIED;
        }
        if (ir_get_monitor_state() != IR_MONITOR_ACTIVE) {
            return IR_ACTION_UNVERIFIED;
        }
        return AXUIElementPerformAction((__bridge AXUIElementRef)item, kAXRaiseAction) == kAXErrorSuccess ?
            IR_ACTION_OK : IR_ACTION_UNVERIFIED;
    }
}

static BOOL prepareAXRead(AXUIElementRef element, CFAbsoluteTime deadline) {
    if (deadline == 0) return YES;
    double left = deadline - CFAbsoluteTimeGetCurrent();
    // The timeout on an AX application does not apply to its descendants.
    return left > 0 && AXUIElementSetMessagingTimeout(element, fmin(left, 0.15)) == kAXErrorSuccess;
}

// WindowServer supplies only the visible IDs, owners and geometry. Titles
// come from AX, so this path needs neither screen pixels nor Screen Recording.
static struct ir_capture_result findAccessibleWindow(NSString *query, NSArray<NSDictionary *> *visible) {
    NSMutableDictionary<NSNumber *, NSMutableArray *> *byOwner = [NSMutableDictionary dictionary];
    for (NSDictionary *info in visible) {
        NSNumber *owner = info[(__bridge NSString *)kCGWindowOwnerPID];
        if (owner.intValue <= 0 || owner.intValue == getpid() ||
            [info[(__bridge NSString *)kCGWindowLayer] intValue] != 0 ||
            [info[(__bridge NSString *)kCGWindowAlpha] doubleValue] <= 0.01) continue;
        if (!byOwner[owner]) byOwner[owner] = [NSMutableArray array];
        [byOwner[owner] addObject:info];
    }
    CFAbsoluteTime deadline = CFAbsoluteTimeGetCurrent() + 1.25;
    struct ir_target_window match = {0};
    NSString *title = nil;
    NSInteger best = 0, matches = 0;
    for (NSNumber *owner in byOwner) {
        if (CFAbsoluteTimeGetCurrent() >= deadline) return (struct ir_capture_result){.status = IR_CAPTURE_FAILED};
        id app = axApplication(owner.intValue);
        for (id object in axArray((__bridge AXUIElementRef)app, kAXWindowsAttribute)) {
            AXUIElementRef window = (__bridge AXUIElementRef)object;
            if (!prepareAXRead(window, deadline)) continue;
            NSString *name = textValue(axRead(window, kAXTitleAttribute));
            if (!name.length || [name rangeOfString:query options:NSCaseInsensitiveSearch].location == NSNotFound) continue;
            NSInteger rank = [name caseInsensitiveCompare:query] == NSOrderedSame ? 2 : 1;
            CGRect frame;
            if (rank < best || !axFrame(window, &frame) || CGRectIsEmpty(frame) ||
                [axRead(window, kAXMinimizedAttribute) boolValue]) continue;
            for (NSDictionary *info in byOwner[owner]) {
                CGRect bounds;
                if (!windowFrame(info, &bounds) || !framesMatch(bounds, frame)) continue;
                CGWindowID number = [info[(__bridge NSString *)kCGWindowNumber] unsignedIntValue];
                if (!number) continue;
                matches = rank == best ? matches + 1 : 1;
                best = rank;
                title = name;
                bounds = CGRectIntegral(bounds);
                match = (struct ir_target_window){number, owner.intValue, (int)bounds.origin.x,
                    (int)bounds.origin.y, (int)bounds.size.width, (int)bounds.size.height};
            }
        }
    }
    if (CFAbsoluteTimeGetCurrent() >= deadline) return (struct ir_capture_result){.status = IR_CAPTURE_FAILED};
    if (matches == 0) return (struct ir_capture_result){.status = IR_CAPTURE_NOT_FOUND};
    if (matches > 1) return (struct ir_capture_result){.status = IR_CAPTURE_AMBIGUOUS};
    return (struct ir_capture_result){.status = IR_CAPTURE_OK, .window_id = match.id, .window_pid = match.pid,
        .window_x = match.x, .window_y = match.y, .window_width = match.width, .window_height = match.height,
        .title = strdup(title.UTF8String)};
}

struct ir_capture_result ir_ax_find_window(const char *title) {
    @autoreleasepool {
        NSString *query = [NSString stringWithUTF8String:title];
        if (!query.length) return (struct ir_capture_result){.status = IR_CAPTURE_NOT_FOUND};
        NSArray *windows = CFBridgingRelease(CGWindowListCopyWindowInfo(
            kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
        if (windows == nil) return (struct ir_capture_result){.status = IR_CAPTURE_FAILED};
        return findAccessibleWindow(query, windows);
    }
}

// Never request AXValue until the role and secure subrole have been checked.
// Actions re-read just the identity attributes, without an enumeration deadline.
static NSDictionary *controlAttributes(AXUIElementRef element, CFAbsoluteTime deadline) {
    static NSArray *identity, *observation;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        identity = @[NSAccessibilityRoleAttribute, NSAccessibilitySubroleAttribute,
                     NSAccessibilityPositionAttribute, NSAccessibilitySizeAttribute,
                     NSAccessibilityIdentifierAttribute, NSAccessibilityTitleAttribute,
                     NSAccessibilityDescriptionAttribute, NSAccessibilityPlaceholderValueAttribute];
        observation = [identity arrayByAddingObjectsFromArray:@[NSAccessibilityEnabledAttribute, NSAccessibilityChildrenAttribute]];
    });
    NSArray *names = deadline == 0 ? identity : observation;
    if (!prepareAXRead(element, deadline)) return nil;
    CFArrayRef raw = NULL;
    AXError status = AXUIElementCopyMultipleAttributeValues(element, (__bridge CFArrayRef)names, 0, &raw);
    NSArray *values = CFBridgingRelease(raw);
    BOOL fallback = status == kAXErrorNotImplemented || status == kAXErrorAttributeUnsupported;
    if (!fallback && (status != kAXErrorSuccess || values.count != names.count)) return nil;

    NSMutableDictionary *result = [NSMutableDictionary dictionaryWithCapacity:names.count];
    for (NSUInteger i = 0; i < names.count; i++) {
        AXError error = kAXErrorSuccess;
        id value;
        if (fallback) {
            if (!prepareAXRead(element, deadline)) return nil;
            CFTypeRef single = NULL;
            error = AXUIElementCopyAttributeValue(element, (__bridge CFStringRef)names[i], &single);
            value = CFBridgingRelease(single);
        } else {
            value = values[i];
            // The batch may contain a different error in each slot.
            axUnbox(value, kAXValueAXErrorType, &error);
        }
        if (error == kAXErrorAttributeUnsupported || error == kAXErrorNoValue) continue;
        if (error != kAXErrorSuccess) return nil;
        if (value != nil && value != NSNull.null) result[names[i]] = value;
    }
    return result;
}

static NSDictionary *identityFromAttributes(NSDictionary *attributes, CGRect *frame) {
    if (!axUnbox(attributes[NSAccessibilityPositionAttribute], kAXValueCGPointType, &frame->origin) ||
        !axUnbox(attributes[NSAccessibilitySizeAttribute], kAXValueCGSizeType, &frame->size) ||
        CGRectIsEmpty(*frame)) return nil;
    NSString *name = textValue(attributes[NSAccessibilityTitleAttribute]);
    if (!name.length) name = textValue(attributes[NSAccessibilityDescriptionAttribute]);
    if (!name.length) name = textValue(attributes[NSAccessibilityPlaceholderValueAttribute]);
    CGRect integral = CGRectIntegral(*frame);
    return @{
        @"name": name,
        @"role": textValue(attributes[NSAccessibilityRoleAttribute]),
        @"subrole": textValue(attributes[NSAccessibilitySubroleAttribute]),
        @"identifier": textValue(attributes[NSAccessibilityIdentifierAttribute]),
        @"bounds": @{@"x": @((int)integral.origin.x), @"y": @((int)integral.origin.y),
                     @"w": @((int)integral.size.width), @"h": @((int)integral.size.height)}
    };
}

static NSDictionary *controlIdentity(AXUIElementRef element) {
    CGRect frame;
    return identityFromAttributes(controlAttributes(element, 0), &frame);
}

static BOOL editableRole(NSString *role) {
    return [role isEqualToString:(__bridge NSString *)kAXTextFieldRole] ||
           [role isEqualToString:(__bridge NSString *)kAXTextAreaRole] ||
           [role isEqualToString:(__bridge NSString *)kAXComboBoxRole];
}

static BOOL secureControl(NSDictionary *identity) {
    return [identity[@"subrole"] isEqualToString:(__bridge NSString *)kAXSecureTextFieldSubrole];
}

static void enumerate(AXUIElementRef element, NSArray<NSNumber *> *path, CGRect window, NSMutableArray *controls,
                      int *remaining, CFAbsoluteTime deadline) {
    if (path.count > 10 || *remaining <= 0 || controls.count >= 80 || CFAbsoluteTimeGetCurrent() >= deadline) {
        return;
    }
    --*remaining;
    NSDictionary *attributes = controlAttributes(element, deadline);
    NSString *role = textValue(attributes[NSAccessibilityRoleAttribute]);
    if (path.count != 0 && ![role isEqualToString:(__bridge NSString *)kAXGroupRole] &&
        ![role isEqualToString:(__bridge NSString *)kAXScrollAreaRole] && role.length != 0) {
        CGRect bounds;
        NSDictionary *identity = identityFromAttributes(attributes, &bounds);
        if (identity != nil && CGRectIntersectsRect(bounds, window)) {
            id state = attributes[NSAccessibilityEnabledAttribute];
            BOOL enabled = state == nil || ([state isKindOfClass:NSNumber.class] && [state boolValue]);
            NSString *value = editableRole(role) && !secureControl(identity) && prepareAXRead(element, deadline) ?
                textValue(axRead(element, kAXValueAttribute)) : @"";
            const NSUInteger valueLimit = 4096;
            BOOL truncated = value.length > valueLimit;
            if (truncated) {
                NSRange boundary = [value rangeOfComposedCharacterSequenceAtIndex:valueLimit];
                value = [value substringToIndex:boundary.location];
            }
            [controls addObject:@{@"identity": identity, @"path": path,
                                  @"enabled": @(enabled),
                                  @"value": value, @"value_truncated": truncated ? @YES : @NO}];
        }
    }
    NSArray *children = attributes[NSAccessibilityChildrenAttribute];
    if (![children isKindOfClass:NSArray.class] || path.count >= 10) return;
    for (NSUInteger index = 0; index < children.count && *remaining > 0 &&
         controls.count < 80 && CFAbsoluteTimeGetCurrent() < deadline; index++) {
        enumerate((__bridge AXUIElementRef)children[index], [path arrayByAddingObject:@(index)], window,
                  controls, remaining, deadline);
    }
}

char *ir_ax_controls(struct ir_target_window target, const char *title) {
    @autoreleasepool {
        if (!AXIsProcessTrusted()) {
            return NULL;
        }
        id window = axWindow(target, [NSString stringWithUTF8String:title], NO);
        if (window == nil) {
            return NULL;
        }
        NSMutableArray *controls = [NSMutableArray array];
        int remaining = 180;
        enumerate((__bridge AXUIElementRef)window, @[], targetFrame(target), controls, &remaining, CFAbsoluteTimeGetCurrent() + 1.25);
        NSData *json = [NSJSONSerialization dataWithJSONObject:controls options:0 error:NULL];
        NSString *encoded = [[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding];
        return encoded == nil ? NULL : strdup(encoded.UTF8String);
    }
}

static id resolveControl(id window, const char *reference, BOOL checkValue) {
    if (reference == NULL) {
        return nil;
    }
    NSData *json = [[NSString stringWithUTF8String:reference] dataUsingEncoding:NSUTF8StringEncoding];
    NSDictionary *identity = [NSJSONSerialization JSONObjectWithData:json options:0 error:NULL];
    id element = window;
    for (NSNumber *step in identity[@"path"]) {
        NSArray *children = axArray((__bridge AXUIElementRef)element, kAXChildrenAttribute);
        if (step.unsignedIntegerValue >= children.count) {
            return nil;
        }
        element = children[step.unsignedIntegerValue];
    }
    AXUIElementRef item = (__bridge AXUIElementRef)element;
    NSDictionary *current = controlIdentity(item);
    if (![current isEqual:identity[@"identity"]]) return nil;
    // A user can keep editing while the agent works. Do not overwrite a
    // changed draft, or read a protected field for comparison.
    if (checkValue && editableRole(current[@"role"]) && !secureControl(current)) {
        if ([identity[@"value_truncated"] boolValue] ||
            ![axRead(item, kAXValueAttribute) isEqual:identity[@"value"]]) return nil;
    }
    return element;
}

static CGRect windowWorkArea(CGRect window) {
    __block CGRect result = CGRectNull;
    dispatch_sync(dispatch_get_main_queue(), ^{
        double best = 0;
        for (NSScreen *screen in NSScreen.screens) {
            NSNumber *idNumber = screen.deviceDescription[@"NSScreenNumber"];
            if (idNumber == nil) continue;
            CGRect display = CGDisplayBounds(idNumber.unsignedIntValue);
            CGRect overlap = CGRectIntersection(window, display);
            double area = CGRectIsEmpty(overlap) ? 0 : overlap.size.width * overlap.size.height;
            if (area <= best) continue;
            best = area;
            CGRect full = screen.frame;
            CGRect visible = screen.visibleFrame;
            result = CGRectMake(display.origin.x + CGRectGetMinX(visible) - CGRectGetMinX(full),
                                display.origin.y + CGRectGetMaxY(full) - CGRectGetMaxY(visible),
                                visible.size.width, visible.size.height);
        }
    });
    return result;
}

static struct ir_window_bounds placementBounds(CGRect frame) {
    return (struct ir_window_bounds){frame.origin.x, frame.origin.y, frame.size.width, frame.size.height};
}

static CGRect placementFrame(struct ir_window_bounds bounds) {
    return CGRectMake(bounds.x, bounds.y, bounds.width, bounds.height);
}

static BOOL setWindowGeometry(AXUIElementRef window, CFStringRef attr, AXValueType type, const void *value) {
    AXValueRef wrapped = AXValueCreate(type, value);
    if (wrapped == NULL) return NO;
    BOOL success = AXUIElementSetAttributeValue(window, attr, wrapped) == kAXErrorSuccess;
    CFRelease(wrapped);
    return success;
}

enum ir_action_status ir_ax_window_action(struct ir_target_window target, const char *title, int maximize, int apply,
                                         struct ir_window_placement *placement) {
    @autoreleasepool {
        placement->changed = 0;
        if (!AXIsProcessTrusted()) {
            return IR_ACTION_PERMISSION;
        }
        id item = axWindow(target, [NSString stringWithUTF8String:title], !maximize);
        if (item == nil) {
            return IR_ACTION_STALE;
        }
        AXUIElementRef window = (__bridge AXUIElementRef)item;
        if ([axRead(window, CFSTR("AXFullScreen")) boolValue]) return IR_ACTION_UNSUPPORTED;
        if (!maximize && [axRead(window, kAXMinimizedAttribute) boolValue]) {
            if (!axSettable(window, kAXMinimizedAttribute)) {
                return IR_ACTION_UNSUPPORTED;
            }
            if (!apply) return IR_ACTION_OK;
            if (ir_get_monitor_state() != IR_MONITOR_ACTIVE) return IR_ACTION_BUSY;
            ir_note_activation(target.pid);
            if (AXUIElementSetAttributeValue(window, kAXMinimizedAttribute, kCFBooleanFalse) != kAXErrorSuccess) {
                return IR_ACTION_UNVERIFIED;
            }
            for (int i = 0; i < 10 && ir_get_monitor_state() == IR_MONITOR_ACTIVE; i++) {
                if ([axRead(window, kAXMinimizedAttribute) isEqual:@NO]) return IR_ACTION_OK;
                usleep(20000);
            }
            return IR_ACTION_UNVERIFIED;
        }
        CGRect current;
        if (!axFrame(window, &current) || CGRectIsEmpty(current)) return IR_ACTION_STALE;
        CGRect desired;
        if (maximize) {
            desired = windowWorkArea(current);
        } else {
            desired = placementFrame(placement->original);
            if (CGRectIsEmpty(desired) || !framesMatch(current, placementFrame(placement->maximized)) ||
                CGRectIsEmpty(windowWorkArea(desired))) {
                return IR_ACTION_UNSUPPORTED;
            }
        }
        if (CGRectIsEmpty(desired)) return IR_ACTION_UNSUPPORTED;
        if (framesMatch(current, desired)) return IR_ACTION_OK;
        if (!axSettable(window, kAXPositionAttribute) || !axSettable(window, kAXSizeAttribute)) {
            return IR_ACTION_UNSUPPORTED;
        }
        if (!apply) return IR_ACTION_OK;
        if (ir_get_monitor_state() != IR_MONITOR_ACTIVE) return IR_ACTION_BUSY;
        if (!setWindowGeometry(window, kAXPositionAttribute, kAXValueCGPointType, &desired.origin) ||
            ir_get_monitor_state() != IR_MONITOR_ACTIVE ||
            !setWindowGeometry(window, kAXSizeAttribute, kAXValueCGSizeType, &desired.size)) {
            return IR_ACTION_UNVERIFIED;
        }
        for (int i = 0; i < 10 && ir_get_monitor_state() == IR_MONITOR_ACTIVE; i++) {
            CGRect after;
            if (axFrame(window, &after) && framesMatch(after, desired)) {
                placement->original = placementBounds(current);
                placement->maximized = placementBounds(after);
                placement->changed = 1;
                return IR_ACTION_OK;
            }
            usleep(20000);
        }
        return IR_ACTION_UNVERIFIED;
    }
}

extern int irDarwinControlAllowed(uintptr_t handle);

enum ir_action_status ir_ax_apply(struct ir_target_window target, const char *title, const char *reference,
                                  enum ir_ax_action action, const char *text, int apply, uintptr_t guard) {
    @autoreleasepool {
        if (!AXIsProcessTrusted()) return IR_ACTION_PERMISSION;
        id window = axWindow(target, [NSString stringWithUTF8String:title], NO);
        if (window == nil) return IR_ACTION_STALE;
        id item = resolveControl(window, reference, guard && action == IR_AX_SET_TEXT);
        if (item == nil) {
            return IR_ACTION_STALE;
        }
        AXUIElementRef element = (__bridge AXUIElementRef)item;
        id enabled = axRead(element, kAXEnabledAttribute);
        if (enabled != nil && ![enabled boolValue]) {
            return IR_ACTION_UNSUPPORTED;
        }
        if (action == IR_AX_SET_TEXT) {
            NSDictionary *identity = controlIdentity(element);
            if (!editableRole(identity[@"role"]) || secureControl(identity) ||
                !axSettable(element, kAXValueAttribute)) {
                return IR_ACTION_UNSUPPORTED;
            }
        } else {
            CFArrayRef supported = NULL;
            if (AXUIElementCopyActionNames(element, &supported) != kAXErrorSuccess) {
                return IR_ACTION_UNSUPPORTED;
            }
            if (![(NSArray *)CFBridgingRelease(supported) containsObject:(__bridge NSString *)kAXPressAction]) {
                return IR_ACTION_UNSUPPORTED;
            }
        }
        if (!apply) {
            return IR_ACTION_OK;
        }
        // AX lookup can block. Check the live usage after resolving the
        // control and before the only call that can change the application.
        if (guard) {
            if (!irDarwinControlAllowed(guard)) return IR_ACTION_BUSY;
        } else {
            if (ir_get_monitor_state() != IR_MONITOR_ACTIVE) return IR_ACTION_BUSY;
            ir_note_activation(target.pid);
        }
        AXError result;
        if (action == IR_AX_SET_TEXT) {
            NSString *requested = [NSString stringWithUTF8String:text];
            result = AXUIElementSetAttributeValue(element, kAXValueAttribute, (__bridge CFStringRef)requested);
            if (result == kAXErrorSuccess && ![axRead(element, kAXValueAttribute) isEqual:requested]) {
                return IR_ACTION_UNVERIFIED;
            }
        } else {
            // Animated window actions can return after the discovery timeout.
            AXUIElementSetMessagingTimeout(element, 0.65f);
            result = AXUIElementPerformAction(element, kAXPressAction);
        }
        return result == kAXErrorSuccess ? IR_ACTION_OK : IR_ACTION_UNVERIFIED;
    }
}

static id focusedEditable(struct ir_target_window target, const char *title) {
    if (!ir_keyboard_target(target, title)) {
        return nil;
    }
    id app = axApplication(target.pid);
    id element = axRead((__bridge AXUIElementRef)app, kAXFocusedUIElementAttribute);
    NSDictionary *identity = element == nil ? nil : controlIdentity((__bridge AXUIElementRef)element);
    return identity != nil && editableRole(identity[@"role"]) && !secureControl(identity) ? element : nil;
}

static BOOL editableTextArea(id item) {
    if (item == nil) return NO;
    AXUIElementRef element = (__bridge AXUIElementRef)item;
    return [axRead(element, kAXRoleAttribute) isEqual:(__bridge NSString *)kAXTextAreaRole] &&
           ![axRead(element, kAXSubroleAttribute) isEqual:(__bridge NSString *)kAXSecureTextFieldSubrole] &&
           axSettable(element, kAXValueAttribute);
}

void *ir_ax_editable_at(struct ir_target_window target, const char *title, int x, int y, int multiline) {
    @autoreleasepool {
        id item = windowElementAt(target, title, x, y);
        if (item == nil) return NULL;
        if (multiline && !editableTextArea(item)) return NULL;
        AXUIElementRef element = (__bridge AXUIElementRef)item;
        if (!editableRole(textValue(axRead(element, kAXRoleAttribute))) ||
            [axRead(element, kAXSubroleAttribute) isEqual:(__bridge NSString *)kAXSecureTextFieldSubrole]) return NULL;
        return (void *)CFBridgingRetain(@{@"element":item});
    }
}

void *ir_ax_expected_text(struct ir_target_window target, const char *title, const char *text,
                          int multiline, void *previous) {
    @autoreleasepool {
        id item = focusedEditable(target, title);
        NSDictionary *prior = (__bridge NSDictionary *)previous;
        if (item == nil || (multiline && !editableTextArea(item)) ||
            (prior != nil && !CFEqual((__bridge CFTypeRef)item, (__bridge CFTypeRef)prior[@"element"]))) {
            return NULL;
        }
        AXUIElementRef element = (__bridge AXUIElementRef)item;
        id value = axRead(element, kAXValueAttribute);
        id selected = axRead(element, kAXSelectedTextRangeAttribute);
        CFRange range;
        if (![value isKindOfClass:NSString.class] || [value length] > 65536 || selected == nil ||
            !axUnbox(selected, kAXValueCFRangeType, &range) ||
            range.location < 0 || range.length < 0 || range.location > [value length] ||
            range.length > [value length] - range.location) {
            return NULL;
        }
        NSString *typed = [NSString stringWithUTF8String:text];
        if (typed == nil) {
            return NULL;
        }
        NSString *expected = [value stringByReplacingCharactersInRange:NSMakeRange(range.location, range.length) withString:typed];
        return (void *)CFBridgingRetain(@{@"element":item, @"value":expected, @"multiline":@(multiline),
                                        @"before":[value substringToIndex:range.location],
                                        @"after":[value substringFromIndex:range.location + range.length], @"typed":typed,
                                        @"caret":@(range.location + typed.length)});
    }
}

int ir_ax_text_target(struct ir_target_window target, const char *title, void *expected) {
    @autoreleasepool {
        if (!ir_keyboard_target(target, title)) return 0;
        NSDictionary *prediction = (__bridge NSDictionary *)expected;
        id app = axApplication(target.pid);
        id item = axRead((__bridge AXUIElementRef)app, kAXFocusedUIElementAttribute);
        return item != nil && CFEqual((__bridge CFTypeRef)item, (__bridge CFTypeRef)prediction[@"element"]);
    }
}

static int matchingInsertedRunes(NSString *value, NSDictionary *prediction) {
    NSString *before = prediction[@"before"], *after = prediction[@"after"], *typed = prediction[@"typed"];
    if (value.length < before.length + after.length ||
        (before.length > 0 && ![value hasPrefix:before]) ||
        (after.length > 0 && ![value hasSuffix:after])) return -1;
    NSUInteger length = MIN(typed.length, value.length - before.length - after.length);
    int runes = 0;
    for (NSUInteger i = 0; i < length; i++) {
        unichar unit = [typed characterAtIndex:i];
        if (unit != [value characterAtIndex:before.length + i]) break;
        if (CFStringIsSurrogateHighCharacter(unit)) {
            i++;
            if (i == length || [typed characterAtIndex:i] != [value characterAtIndex:before.length + i]) break;
        }
        runes++;
    }
    return runes;
}

int ir_ax_verify_text(struct ir_target_window target, const char *title, void *expected, int *matching) {
    @autoreleasepool {
        *matching = -1;
        NSDictionary *prediction = (__bridge NSDictionary *)expected;
        id item = focusedEditable(target, title);
        if (item == nil || !CFEqual((__bridge CFTypeRef)item, (__bridge CFTypeRef)prediction[@"element"])) {
            return 0;
        }
        AXUIElementRef element = (__bridge AXUIElementRef)item;
        id value = axRead(element, kAXValueAttribute);
        if (![value isKindOfClass:NSString.class]) return 0;
        if (![value isEqual:prediction[@"value"]]) {
            *matching = matchingInsertedRunes(value, prediction);
            return 0;
        }
        if (![prediction[@"multiline"] boolValue]) return 1;
        CFRange selection;
        BOOL settled = axUnbox(axRead(element, kAXSelectedTextRangeAttribute), kAXValueCFRangeType, &selection) &&
                       selection.length == 0 && selection.location == [prediction[@"caret"] longLongValue];
        if (!settled) *matching = matchingInsertedRunes(value, prediction);
        return settled;
    }
}

void ir_ax_free_text(void *expected) {
    if (expected != NULL) CFRelease(expected);
}
