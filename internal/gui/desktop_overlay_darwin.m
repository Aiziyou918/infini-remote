//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <QuartzCore/QuartzCore.h>
#include <math.h>
#include <stdbool.h>
#include <stdatomic.h>
#include "desktop_darwin.h"

extern void irDarwinEndUsage(uintptr_t handle);

static atomic_bool usageActive;
static atomic_bool noticeVisible;
static NSArray<NSPanel *> *usagePanels;
static NSArray<NSPanel *> *usageButtons;
static NSArray<NSTextField *> *usageTitles;
static NSArray<NSTextField *> *usageHints;
static NSTimer *usageTimer;
static double usageDeadline;
static uintptr_t usageHandle;

static NSColor *rgb(int r, int g, int b) {
    return [NSColor colorWithSRGBRed:r / 255.0 green:g / 255.0 blue:b / 255.0 alpha:1];
}

static BOOL foregroundCoversDisplay(void) {
    pid_t front = NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier;
    if (front <= 0) {
        return NO;
    }
    NSArray *windows = CFBridgingRelease(CGWindowListCopyWindowInfo(
        kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
    for (NSDictionary *window in windows) {
        if ([window[(__bridge NSString *)kCGWindowOwnerPID] intValue] != front ||
            [window[(__bridge NSString *)kCGWindowLayer] intValue] != 0) {
            continue;
        }
        CGRect bounds;
        if (!CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)window[(__bridge NSString *)kCGWindowBounds], &bounds)) {
            continue;
        }
        for (NSScreen *screen in NSScreen.screens) {
            CGDirectDisplayID displayID = [screen.deviceDescription[@"NSScreenNumber"] unsignedIntValue];
            CGRect display = CGDisplayBounds(displayID);
            if (fabs(CGRectGetMinX(bounds) - CGRectGetMinX(display)) < 2 &&
                fabs(CGRectGetMinY(bounds) - CGRectGetMinY(display)) < 2 &&
                CGRectGetWidth(bounds) >= CGRectGetWidth(display) - 2 &&
                CGRectGetHeight(bounds) >= CGRectGetHeight(display) - 2) {
                return YES;
            }
        }
    }
    return NO;
}

static void refreshUsage(void) {
    BOOL operating = usageDeadline > 0;
    BOOL visible = ir_desktop_session_active() && (operating || !foregroundCoversDisplay());
    NSInteger seconds = MAX(0, (NSInteger)ceil(usageDeadline - NSDate.date.timeIntervalSince1970));
    NSString *title = operating ? @"AI 正在操作桌面" : @"AI 正在使用桌面";
    NSString *hint = operating ? [NSString stringWithFormat:@"移动鼠标或按键停止 · %ld 秒", (long)seconds] :
                                 @"你可以继续操作桌面";
    for (NSTextField *label in usageTitles) {
        if (![label.stringValue isEqualToString:title]) {
            label.stringValue = title;
        }
    }
    for (NSTextField *label in usageHints) {
        if (![label.stringValue isEqualToString:hint]) {
            label.stringValue = hint;
        }
    }
    if (visible != atomic_load(&noticeVisible)) {
        for (NSPanel *panel in usagePanels) {
            if (visible) {
                [panel orderFrontRegardless];
            } else {
                [panel orderOut:nil];
            }
        }
        atomic_store(&noticeVisible, visible);
    }
}

static void hidePanels(void) {
    atomic_store(&noticeVisible, false);
    for (NSPanel *panel in usagePanels) {
        [panel orderOut:nil];
    }
    usagePanels = nil;
    usageButtons = nil;
    usageTitles = nil;
    usageHints = nil;
}

static void stopUsage(void) {
    atomic_store(&usageActive, false);
    [usageTimer invalidate];
    usageTimer = nil;
    usageDeadline = 0;
    usageHandle = 0;
    hidePanels();
}

// Invalidate in-flight observations and input even when a display disappears
// and returns before the next client request.
static void loseDesktop(void) {
    ir_desktop_changed();
    uintptr_t handle = usageHandle;
    stopUsage();
    if (handle != 0) irDarwinEndUsage(handle);
}

@interface IRUsageButton : NSButton
@end

@implementation IRUsageButton
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
    return YES;
}
- (void)endUsage:(id)sender {
    uintptr_t handle = usageHandle;
    stopUsage();
    if (handle != 0) {
        irDarwinEndUsage(handle);
    }
}
@end

static NSPanel *noticePanel(NSRect frame, BOOL ignoresMouse) {
    NSPanel *panel = [[NSPanel alloc] initWithContentRect:frame
        styleMask:NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel
        backing:NSBackingStoreBuffered defer:NO];
    panel.backgroundColor = NSColor.clearColor;
    panel.opaque = NO;
    panel.hasShadow = NO;
    panel.hidesOnDeactivate = NO;
    panel.ignoresMouseEvents = ignoresMouse;
    panel.level = NSStatusWindowLevel;
    panel.title = @"Infini Remote Desktop Notice";
    panel.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
                               NSWindowCollectionBehaviorFullScreenAuxiliary |
                               NSWindowCollectionBehaviorIgnoresCycle;
    // Other screen-sharing apps should show the notice. Our own desktop captures
    // exclude the worker's windows through their ScreenCaptureKit filters.
    panel.sharingType = NSWindowSharingReadOnly;
    return panel;
}

static NSColor *glowColor(CGFloat position) {
    return [NSColor colorWithSRGBRed:(94 + (172 - 94) * position) / 255.0
                              green:(237 + (140 - 237) * position) / 255.0
                               blue:(224 + (253 - 224) * position) / 255.0 alpha:1];
}

static void addGlow(NSView *view, NSRect frame, CGPoint from, CGPoint to, CGFloat near, CGFloat far, BOOL horizontal) {
    CAGradientLayer *strip = [CAGradientLayer layer];
    strip.frame = frame;
    strip.colors = @[(__bridge id)glowColor(near).CGColor, (__bridge id)glowColor(far).CGColor];
    strip.startPoint = CGPointZero;
    strip.endPoint = horizontal ? CGPointMake(1, 0) : CGPointMake(0, 1);
    CAGradientLayer *fade = [CAGradientLayer layer];
    fade.frame = strip.bounds;
    fade.colors = @[(__bridge id)[NSColor colorWithWhite:1 alpha:0.92].CGColor,
                    (__bridge id)[NSColor colorWithWhite:1 alpha:0.52].CGColor,
                    (__bridge id)[NSColor colorWithWhite:1 alpha:0.23].CGColor,
                    (__bridge id)[NSColor colorWithWhite:1 alpha:0.06].CGColor,
                    (__bridge id)NSColor.clearColor.CGColor];
    fade.startPoint = from;
    fade.endPoint = to;
    strip.mask = fade;
    [view.layer addSublayer:strip];
}

static NSPanel *glowPanel(NSScreen *screen) {
    NSPanel *panel = noticePanel(screen.frame, YES);
    NSView *view = panel.contentView;
    view.wantsLayer = YES;
    CGFloat w = NSWidth(view.bounds), h = NSHeight(view.bounds);
    CGFloat d = MIN(34, MIN(w, h) / 3);
    addGlow(view, NSMakeRect(0, h-d, w, d), CGPointMake(0, 1), CGPointZero, 0, 0.74, YES);
    addGlow(view, NSMakeRect(0, 0, w, d), CGPointZero, CGPointMake(0, 1), 0.26, 1, YES);
    addGlow(view, NSMakeRect(0, d, d, h-2*d), CGPointZero, CGPointMake(1, 0), 0.26, 0, NO);
    addGlow(view, NSMakeRect(w-d, d, d, h-2*d), CGPointMake(1, 0), CGPointZero, 1, 0.74, NO);
    return panel;
}

static NSTextField *noticeLabel(NSView *card, NSRect frame, CGFloat size, NSFontWeight weight, NSColor *color) {
    NSTextField *label = [NSTextField labelWithString:@""];
    label.font = [NSFont systemFontOfSize:size weight:weight];
    label.textColor = color;
    label.frame = frame;
    label.lineBreakMode = NSLineBreakByTruncatingTail;
    [card addSubview:label];
    return label;
}

static BOOL createPanels(void) {
    NSArray<NSScreen *> *screens = NSScreen.screens;
    if (screens.count == 0) {
        return NO;
    }
    NSMutableArray<NSPanel *> *panels = [NSMutableArray array];
    NSMutableArray<NSPanel *> *buttons = [NSMutableArray array];
    NSMutableArray<NSTextField *> *titles = [NSMutableArray array];
    NSMutableArray<NSTextField *> *hints = [NSMutableArray array];
    for (NSScreen *screen in screens) {
        [panels addObject:glowPanel(screen)];
        NSRect area = screen.visibleFrame;
        CGFloat width = MIN(288, NSWidth(area) - 26);
        CGFloat top = MIN(68, MAX(26, floor(NSHeight(area) / 17)));
        NSRect frame = NSMakeRect(NSMidX(area) - width/2, NSMaxY(area) - top - 64, width, 64);
        NSPanel *card = noticePanel(frame, YES);
        NSView *view = card.contentView;
        view.wantsLayer = YES;
        view.layer.backgroundColor = rgb(22, 28, 43).CGColor;
        view.layer.cornerRadius = 17;
        view.layer.masksToBounds = YES;
        CALayer *line = [CALayer layer];
        line.backgroundColor = rgb(83, 119, 148).CGColor;
        line.frame = NSMakeRect(0, 0, width, 1);
        [view.layer addSublayer:line];
        CALayer *dot = [CALayer layer];
        dot.backgroundColor = rgb(129, 235, 223).CGColor;
        dot.cornerRadius = 4;
        dot.frame = NSMakeRect(17, 28, 8, 8);
        [view.layer addSublayer:dot];
        [titles addObject:noticeLabel(view, NSMakeRect(37, 32, width-100, 23), 17, NSFontWeightSemibold, NSColor.whiteColor)];
        [hints addObject:noticeLabel(view, NSMakeRect(37, 10, width-100, 20), 12, NSFontWeightRegular, rgb(184, 202, 211))];
        [panels addObject:card];

        NSRect buttonFrame = NSMakeRect(NSMaxX(frame)-59, NSMidY(frame)-13.5, 47, 27);
        NSPanel *buttonPanel = noticePanel(buttonFrame, NO);
        IRUsageButton *button = [[IRUsageButton alloc] initWithFrame:buttonPanel.contentView.bounds];
        button.bordered = NO;
        button.wantsLayer = YES;
        button.layer.backgroundColor = rgb(48, 57, 72).CGColor;
        button.layer.cornerRadius = 5;
        button.attributedTitle = [[NSAttributedString alloc] initWithString:@"结束" attributes:@{
            NSForegroundColorAttributeName: NSColor.whiteColor,
            NSFontAttributeName: [NSFont systemFontOfSize:12]
        }];
        button.target = button;
        button.action = @selector(endUsage:);
        [buttonPanel.contentView addSubview:button];
        [panels addObject:buttonPanel];
        [buttons addObject:buttonPanel];
    }
    usagePanels = panels;
    usageButtons = buttons;
    usageTitles = titles;
    usageHints = hints;
    refreshUsage();
    return YES;
}

void ir_run_app(void) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
        NSNotificationCenter *sessions = NSWorkspace.sharedWorkspace.notificationCenter;
        id resigned = [sessions addObserverForName:NSWorkspaceSessionDidResignActiveNotification
            object:nil queue:NSOperationQueue.mainQueue usingBlock:^(NSNotification *note) {
                loseDesktop();
            }];
        id observer = [NSNotificationCenter.defaultCenter addObserverForName:NSApplicationDidChangeScreenParametersNotification
            object:NSApp queue:nil usingBlock:^(NSNotification *note) {
                if (ir_desktop_is_isolated()) {
                    loseDesktop();
                    return;
                }
                if (!atomic_load(&usageActive)) {
                    return;
                }
                hidePanels();
                if (!createPanels()) {
                    uintptr_t handle = usageHandle;
                    stopUsage();
                    if (handle != 0) {
                        irDarwinEndUsage(handle);
                    }
                }
            }];
        [NSApp run];
        [sessions removeObserver:resigned];
        [NSNotificationCenter.defaultCenter removeObserver:observer];
    }
}

void ir_stop_app(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        [NSApp stop:nil];
        [NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined
                                          location:NSZeroPoint modifierFlags:0 timestamp:0
                                      windowNumber:0 context:nil subtype:0 data1:0 data2:0]
                 atStart:NO];
    });
}

int ir_show_usage(uintptr_t handle) {
    __block BOOL shown = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (!ir_desktop_session_active() || !createPanels()) {
            return;
        }
        usageHandle = handle;
        atomic_store(&usageActive, true);
        usageTimer = [NSTimer timerWithTimeInterval:0.2 repeats:YES block:^(NSTimer *timer) {
            if (ir_desktop_is_isolated() && !ir_desktop_session_active()) {
                loseDesktop();
                return;
            }
            refreshUsage();
        }];
        [NSRunLoop.mainRunLoop addTimer:usageTimer forMode:NSRunLoopCommonModes];
        shown = YES;
    });
    return shown;
}

void ir_hide_usage(void) {
    dispatch_sync(dispatch_get_main_queue(), ^{ stopUsage(); });
}

int ir_usage_active(void) {
    return atomic_load(&usageActive);
}

NSSet *ir_usage_window_ids(void) {
    __block NSSet *result;
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSMutableSet *ids = [NSMutableSet setWithCapacity:usagePanels.count];
        for (NSPanel *panel in usagePanels) {
            if (panel.isVisible && panel.windowNumber > 0) [ids addObject:@(panel.windowNumber)];
        }
        result = ids;
    });
    return result;
}

int ir_usage_visible(void) {
    return atomic_load(&noticeVisible);
}

int ir_desktop_fullscreen(void) {
    __block BOOL full = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{ full = foregroundCoversDisplay(); });
    return full;
}

int ir_usage_button_at(int x, int y) {
    __block BOOL reserved = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        CGFloat screenHeight = NSHeight(NSScreen.screens.firstObject.frame);
        NSPoint point = NSMakePoint(x, screenHeight-y);
        for (NSPanel *panel in usageButtons) {
            if (panel.visible && NSPointInRect(point, panel.frame)) {
                reserved = YES;
                break;
            }
        }
    });
    return reserved;
}

int ir_set_usage_deadline(double unix_time) {
    __block BOOL visible = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (atomic_load(&usageActive)) {
            usageDeadline = unix_time;
            refreshUsage();
            visible = atomic_load(&noticeVisible);
        }
    });
    return visible;
}
