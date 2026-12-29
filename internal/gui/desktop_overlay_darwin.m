//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <QuartzCore/QuartzCore.h>
#include <math.h>
#include <stdbool.h>
#include <stdatomic.h>
#include "desktop_darwin.h"
#include "mac_app_darwin.h"

extern void irDarwinEndUsage(uintptr_t handle);

static atomic_bool usageActive;
static atomic_bool noticeVisible;
static NSArray<NSPanel *> *usagePanels;
static NSArray<NSPanel *> *usageButtons;
static NSPanel *outlinePanel, *pausePanel;
extern void irDarwinRefreshNotice(uintptr_t,uint64_t);
extern void irDarwinNoticeCommand(uintptr_t,int);
static void refreshUsage(void);
static void stopUsage(void);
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

// The panel never becomes key, even while its controls are being dragged.
@interface IRNoticePanel : NSPanel
@end
@implementation IRNoticePanel
- (BOOL)canBecomeKeyWindow {
    return NO;
}
- (BOOL)canBecomeMainWindow {
    return NO;
}
@end

@interface IRNoticeView : NSView
@property(nonatomic) CGFloat previewWidth;
@property(nonatomic) NSPoint anchor;
@property(nonatomic) NSPoint start;
@property(nonatomic) CGFloat initialWidth;
@property(nonatomic) NSInteger pressed;
@property(nonatomic) NSInteger hover;
@property(nonatomic) BOOL expanded;
@property(nonatomic) BOOL watching;
@property(nonatomic) NSInteger hold;
@property(nonatomic) NSString *activity;
@property(nonatomic) NSImage *preview;
@property(nonatomic) NSPoint marker;
@property(nonatomic) uint64_t version;
@property(nonatomic) NSInteger remaining;
@property(nonatomic) CGWindowID targetID;
@property(nonatomic) pid_t targetPID;
- (void)refresh;
@end
static IRNoticeView *notice;

static void pill(NSRect rect, CGFloat radius, NSColor *color) {
    [color setFill];
    [[NSBezierPath bezierPathWithRoundedRect:rect xRadius:radius yRadius:radius] fill];
}
static void label(NSString *text, NSRect rect, CGFloat size, NSColor *color, BOOL center) {
    NSMutableParagraphStyle *style = [NSMutableParagraphStyle new];
    style.alignment = center ? NSTextAlignmentCenter : NSTextAlignmentLeft;
    style.lineBreakMode = NSLineBreakByTruncatingTail;
    NSFont *font = [NSFont systemFontOfSize:size weight:size > 13 ? NSFontWeightSemibold : NSFontWeightMedium];
    rect.origin.y += (rect.size.height - (font.ascender - font.descender + font.leading)) / 2;
    [text drawInRect:rect
        withAttributes:@{
            NSFontAttributeName : font,
            NSForegroundColorAttributeName : color,
            NSParagraphStyleAttributeName : style
        }];
}

@implementation IRNoticeView
- (BOOL)isFlipped {
    return YES;
}
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
    return YES;
}
- (BOOL)acceptsFirstResponder {
    return NO;
}
- (NSRect)button:(NSInteger)i {
    return NSMakeRect(NSWidth(self.bounds) - 11 - (5 - i) * 50, 9, 47, 28);
}
- (NSInteger)hit:(NSPoint)p {
    if (!NSPointInRect(p, self.bounds))
        return -1;
    for (NSInteger i = 0; i < 5; i++)
        if (NSPointInRect(p, [self button:i]))
            return i;
    if (self.watching && p.x > NSWidth(self.bounds) - 28 && p.y > NSHeight(self.bounds) - 25)
        return 6;
    return p.y < 46 ? 5 : 7;
}
- (void)place:(NSPoint)top {
    NSScreen *screen = self.window.screen ?: NSScreen.mainScreen;
    for (NSScreen *s in NSScreen.screens)
        if (NSPointInRect(top, s.frame)) {
            screen = s;
            break;
        }
    NSRect area = screen.visibleFrame;
    CGFloat w = MIN(self.watching ? self.previewWidth : 394, NSWidth(area));
    CGFloat h = MIN(self.watching ? 92 + floor((w - 24) * 9 / 16) : (self.expanded ? 75 : 46), NSHeight(area));
    NSRect rect = NSMakeRect(MAX(NSMinX(area), MIN(top.x, NSMaxX(area) - w)),
                             MAX(NSMinY(area), MIN(top.y - h, NSMaxY(area) - h)), w, h);
    if (!NSEqualRects(rect, self.window.frame))
        [self.window setFrame:rect display:YES];
}
- (void)refresh {
    NSInteger hover = [self hit:[self convertPoint:self.window.mouseLocationOutsideOfEventStream fromView:nil]];
    NSInteger remaining = MAX(0, (NSInteger)ceil(usageDeadline - NSDate.date.timeIntervalSince1970));
    BOOL expanded = hover >= 0 || self.hold || remaining || self.watching;
    if (self.hover != hover || self.remaining != remaining || self.expanded != expanded) {
        self.hover = hover;
        self.remaining = remaining;
        self.expanded = expanded;
        self.needsDisplay = YES;
    }
    NSRect frame = self.window.frame;
    [self place:NSMakePoint(NSMinX(frame), NSMaxY(frame))];
}
- (void)mouseDown:(NSEvent *)event {
    self.pressed = [self hit:[self convertPoint:event.locationInWindow fromView:nil]];
    self.start = NSEvent.mouseLocation;
    self.initialWidth = self.previewWidth;
    self.anchor = NSMakePoint(NSMinX(self.window.frame), NSMaxY(self.window.frame));
}
- (void)mouseDragged:(NSEvent *)event {
    NSPoint p = NSEvent.mouseLocation;
    if (self.pressed == 5)
        [self place:NSMakePoint(self.anchor.x + p.x - self.start.x, self.anchor.y + p.y - self.start.y)];
    if (self.pressed == 6) {
        self.previewWidth = MAX(394, MIN(880, self.initialWidth + p.x - self.start.x));
        [self place:self.anchor];
    }
}
- (void)mouseUp:(NSEvent *)event {
    NSInteger i = self.pressed;
    self.pressed = -1;
    NSUserDefaults *prefs = NSUserDefaults.standardUserDefaults;
    if (i == 5 || i == 6) {
        [prefs setObject:NSStringFromPoint(NSMakePoint(NSMinX(self.window.frame), NSMaxY(self.window.frame)))
                  forKey:@"IRNoticePosition"];
        [prefs setDouble:self.previewWidth forKey:@"IRNoticeWidth"];
        return;
    }
    if (!usageHandle || i < 0 || i >= 5 || i != [self hit:[self convertPoint:event.locationInWindow fromView:nil]])
        return;
    if (i == 4) {
        uintptr_t handle = usageHandle;
        stopUsage();
        irDarwinEndUsage(handle);
        return;
    }
    irDarwinNoticeCommand(usageHandle, (int)i);
    if (i <= 1)
        [prefs setBool:i == 1 forKey:@"IRNoticeWatch"];
    refreshUsage();
}
- (void)drawRect:(NSRect)dirty {
    CGFloat w = NSWidth(self.bounds), h = NSHeight(self.bounds);
    NSColor *muted = rgb(193, 205, 216), *tint = self.hold ? rgb(255, 203, 115) : rgb(103, 223, 197);
    pill(self.bounds, 14, rgb(26, 32, 40));
    pill(NSMakeRect(14, 19, 8, 8), 4, tint);
    NSString *title = self.hold == 2 ? @"你已接管" : (self.hold == 1 ? @"Agent 已暂停" : @"Agent 使用中");
    label(title, NSMakeRect(31, 0, 101, 46), 14, NSColor.whiteColor, NO);
    NSArray *labels =
        @[ @"静默", @"旁观", self.hold == 1 ? @"继续" : @"暂停", self.hold == 2 ? @"交还" : @"接管", @"结束" ];
    NSInteger selected = self.hold ? self.hold + 1 : (self.watching ? 1 : 0);
    for (NSInteger i = 0; i < 5; i++) {
        NSRect rect = [self button:i];
        NSColor *bg = i == 4 ? rgb(72, 48, 60) : rgb(43, 50, 57);
        if (i == self.hover)
            bg = rgb(55, 69, 83);
        pill(rect, 6, i == selected ? tint : bg);
        label(labels[i], rect, 12,
              i == selected ? rgb(24, 35, 43) : (i == 4 ? rgb(255, 182, 185) : NSColor.whiteColor), YES);
    }
    if (!self.expanded)
        return;
    NSString *hint = self.activity ?: @"等待首次观察";
    if (self.remaining > 0)
        hint = [NSString stringWithFormat:@"%@  ·  移动鼠标或按键停止  ·  %ld 秒", hint, (long)self.remaining];
    if (self.hold)
        hint = self.hold == 2 ? @"已接管 · 点击交还后，Agent 需重新观察" : @"已暂停 · 仅可在本机继续";
    label(hint, NSMakeRect(15, 42, w - 27, 28), 12, muted, NO);
    if (!self.watching)
        return;
    NSRect r = NSMakeRect(12, 72, w - 24, h - 91);
    pill(r, 6, rgb(13, 16, 23));
    NSSize s = self.preview.size;
    if (!self.hold && s.width > 0 && s.height > 0) {
        CGFloat factor = MIN(NSWidth(r) / s.width, NSHeight(r) / s.height);
        r = NSInsetRect(r, (NSWidth(r) - s.width * factor) / 2, (NSHeight(r) - s.height * factor) / 2);
        [self.preview drawInRect:r
                        fromRect:NSZeroRect
                       operation:NSCompositingOperationSourceOver
                        fraction:1
                  respectFlipped:YES
                           hints:nil];
        if (self.marker.x >= 0) {
            NSRect dot = NSMakeRect(NSMinX(r) + NSWidth(r) * self.marker.x - 8,
                                    NSMinY(r) + NSHeight(r) * self.marker.y - 8, 16, 16);
            pill(dot, 8, NSColor.whiteColor);
            pill(NSInsetRect(dot, 2, 2), 6, rgb(146, 95, 241));
            pill(NSInsetRect(dot, 6, 6), 2, NSColor.whiteColor);
        }
    } else
        label(self.hold ? @"已停止预览" : @"等待目标画面", r, 12, muted, YES);
    label(@"◢", NSMakeRect(w - 24, h - 22, 21, 22), 12, muted, YES);
}
@end

// Keep a real button for VoiceOver and first-click access without activating
// the worker. The outline is a separate click-through panel.
@interface IRPauseButton : NSButton
@end
@implementation IRPauseButton
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
    return YES;
}
- (void)pauseAgent:(id)sender {
    [self accessibilityPerformPress];
}
- (BOOL)accessibilityPerformPress {
    if (!usageHandle || self.window != pausePanel || !pausePanel.visible || notice.hold) return NO;
    irDarwinNoticeCommand(usageHandle, 2);
    refreshUsage();
    return YES;
}
- (void)drawRect:(NSRect)dirty {
    NSColor *mint = rgb(103, 223, 197);
    pill(self.bounds, 10, mint);
    pill(NSInsetRect(self.bounds, 1.5, 1.5), 8.5, self.highlighted ? rgb(43, 73, 75) : rgb(26, 32, 40));
    pill(NSMakeRect(12, 9, 3, 12), 1, mint);
    pill(NSMakeRect(18, 9, 3, 12), 1, mint);
    label(self.title, NSMakeRect(25, 0, NSWidth(self.bounds)-32, 30), 12, NSColor.whiteColor, YES);
}
@end

void ir_update_usage(const char *activity, const void *image, size_t size, uint64_t version, int watching,
                     int hold, double marker_x, double marker_y, uint32_t window_id, int window_pid) {
    notice.targetID = window_id;
    notice.targetPID = window_pid;
    if (notice.version != version || !notice.activity) {
        notice.version = version;
        notice.watching = watching;
        notice.hold = hold;
        notice.activity = [NSString stringWithUTF8String:activity];
        notice.preview =
            image && size ? [[NSImage alloc] initWithData:[NSData dataWithBytes:image length:size]] : nil;
        notice.needsDisplay = YES;
    }
    NSPoint point = NSMakePoint(marker_x, marker_y);
    if (!NSEqualPoints(notice.marker, point)) {
        notice.marker = point;
        notice.needsDisplay = YES;
    }
}

// Quartz and AppKit both use points here, including on Retina displays.
// Prefer the outside of the title bar, with room for the permanent notice.
static NSRect pauseFrame(NSRect window, NSRect area, NSRect card) {
    NSRect visible = NSIntersectionRect(window, area);
    const CGFloat w = 112, h = 30;
    if (NSWidth(visible) < w + 12 || NSHeight(visible) < h + 6) return NSZeroRect;
    CGFloat right = NSMaxX(visible) - w - 6, center = floor(NSMidX(visible) - w/2);
    CGFloat top = NSMaxY(visible);
    NSRect choices[] = {
        NSMakeRect(right, top + 2, w, h), NSMakeRect(center, top + 2, w, h),
        NSMakeRect(right, NSMinY(visible) - h - 2, w, h),
        NSMakeRect(right, top - h - 3, w, h), NSMakeRect(center, top - h - 3, w, h),
        NSMakeRect(right, NSMinY(visible) + 3, w, h)
    };
    for (size_t i = 0; i < sizeof(choices)/sizeof(choices[0]); i++)
        if (NSContainsRect(area, choices[i]) && !NSIntersectsRect(choices[i], card))
            return choices[i];
    return NSZeroRect;
}

static void placeMarker(NSPanel *panel, NSRect rect) {
    if (NSIsEmptyRect(rect)) {
        if (panel.visible) [panel orderOut:nil];
        return;
    }
    if (!NSEqualRects(panel.frame, rect)) [panel setFrame:rect display:YES];
    // Stay directly above the target in the normal window stack, so unrelated
    // windows covering it also cover its marker.
    [panel orderWindow:NSWindowAbove relativeTo:notice.targetID];
}

static void refreshWindowMarker(BOOL visible) {
    NSRect frame = NSZeroRect, button = NSZeroRect;
    if (visible && !notice.hold && notice.targetID && notice.targetPID > 0) {
        CGRect bounds = ir_visible_window_bounds(notice.targetID, notice.targetPID);
        if (!CGRectIsEmpty(bounds)) {
            NSRect window = NSMakeRect(CGRectGetMinX(bounds),
                NSMaxY(NSScreen.screens.firstObject.frame) - CGRectGetMaxY(bounds),
                CGRectGetWidth(bounds), CGRectGetHeight(bounds));
            CGFloat largest = 0;
            for (NSScreen *screen in NSScreen.screens) {
                NSRect overlap = NSIntersectionRect(window, screen.frame);
                CGFloat area = NSWidth(overlap) * NSHeight(overlap);
                if (area > largest) {
                    largest = area;
                    frame = window;
                    button = pauseFrame(window, screen.visibleFrame, notice.window.frame);
                }
            }
        }
    }
    placeMarker(outlinePanel, frame);
    placeMarker(pausePanel, button);
}

static void refreshUsage(void) {
    if (!usageHandle || !notice)
        return;
    irDarwinRefreshNotice(usageHandle, notice.version);
    [notice refresh];
    BOOL visible = ir_desktop_session_active();
    refreshWindowMarker(visible);
    for (NSPanel *panel in usagePanels) {
        if (panel == outlinePanel || panel == pausePanel) continue;
        BOOL show = visible && (panel == notice.window || (usageDeadline > 0 && !notice.hold));
        if (show && !panel.visible)
            [panel orderFrontRegardless];
        if (!show && panel.visible)
            [panel orderOut:nil];
    }
    ir_menu_update(usageHandle, notice.hold, usageDeadline > 0 && !notice.hold);
    atomic_store(&noticeVisible, visible);
}

static void hidePanels(void) {
    atomic_store(&noticeVisible, false);
    for (NSPanel *panel in usagePanels) {
        [panel orderOut:nil];
    }
    usagePanels = nil;
    usageButtons = nil;
    outlinePanel = nil;
    pausePanel = nil;
    notice = nil;
}

static void stopUsage(void) {
    atomic_store(&usageActive, false);
    [usageTimer invalidate];
    usageTimer = nil;
    usageDeadline = 0;
    usageHandle = 0;
    ir_menu_update(0, 0, NO);
    hidePanels();
}

void ir_menu_command(uintptr_t handle, enum ir_menu_action action) {
    if (!handle || handle != usageHandle || !notice) return;
    if (action == IRMenuEnd) {
        stopUsage();
        irDarwinEndUsage(handle);
        return;
    }
    // Pause is one-way. A repeated shortcut or a menu left open before the
    // hold cannot resume a paused session or give back a local takeover.
    if ((action == IRMenuPause && !notice.hold) || (action == IRMenuResume && notice.hold == 1))
        irDarwinNoticeCommand(handle, 2);
    else if (action == IRMenuReturn && notice.hold == 2)
        irDarwinNoticeCommand(handle, 3);
    else return;
    refreshUsage();
}

// Invalidate in-flight observations and input even when a display disappears
// and returns before the next client request.
static void loseDesktop(void) {
    ir_desktop_changed();
    uintptr_t handle = usageHandle;
    stopUsage();
    if (handle != 0) irDarwinEndUsage(handle);
}

static NSPanel *noticePanel(NSRect frame, BOOL ignoresMouse) {
    NSPanel *panel = [[IRNoticePanel alloc] initWithContentRect:frame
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

static BOOL createPanels(void) {
    NSScreen *screen = NSScreen.screens.firstObject;
    if (!screen || !usageHandle)
        return NO;
    NSMutableArray<NSPanel *> *panels = [NSMutableArray array];
    for (NSScreen *display in NSScreen.screens)
        [panels addObject:glowPanel(display)];
    NSUserDefaults *prefs = NSUserDefaults.standardUserDefaults;
    NSRect area = screen.visibleFrame;
    NSString *position = [prefs stringForKey:@"IRNoticePosition"];
    NSPoint top = position ? NSPointFromString(position) : NSMakePoint(NSMidX(area) - 197, NSMaxY(area) - 48);
    NSPanel *card = noticePanel(NSMakeRect(top.x, top.y - 46, 394, 46), NO);
    notice = [[IRNoticeView alloc] initWithFrame:card.contentView.bounds];
    notice.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
    notice.pressed = -1;
    notice.hover = -1;
    CGFloat width = [prefs doubleForKey:@"IRNoticeWidth"];
    notice.previewWidth = width >= 394 && width <= 880 ? width : 484;
    card.contentView = notice;
    card.hasShadow = YES;
    [panels addObject:card];

    outlinePanel = noticePanel(NSMakeRect(0, 0, 100, 100), YES);
    outlinePanel.level = NSNormalWindowLevel;
    outlinePanel.animationBehavior = NSWindowAnimationBehaviorNone;
    NSView *outline = outlinePanel.contentView;
    outline.wantsLayer = YES;
    outline.layer.cornerRadius = 11;
    outline.layer.borderColor = rgb(103, 223, 197).CGColor;
    outline.layer.borderWidth = 3;
    [panels addObject:outlinePanel];

    pausePanel = noticePanel(NSMakeRect(0, 0, 112, 30), NO);
    pausePanel.level = NSNormalWindowLevel;
    pausePanel.animationBehavior = NSWindowAnimationBehaviorNone;
    IRPauseButton *pause = [[IRPauseButton alloc] initWithFrame:pausePanel.contentView.bounds];
    pause.title = @"暂停 Agent";
    pause.bordered = NO;
    pause.target = pause;
    pause.action = @selector(pauseAgent:);
    pause.accessibilityLabel = @"暂停 Agent 桌面控制";
    pause.toolTip = @"暂停后，只能在本机继续";
    pausePanel.contentView = pause;
    [panels addObject:pausePanel];
    usagePanels = panels;
    usageButtons = @[ card, pausePanel ];
    irDarwinNoticeCommand(usageHandle, [prefs boolForKey:@"IRNoticeWatch"] ? 1 : 0);
    refreshUsage();
    return YES;
}

void ir_run_app(void) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
        ir_menu_start();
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
        ir_menu_stop();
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
        usageHandle = handle;
        if (!ir_desktop_session_active() || !createPanels()) {
            usageHandle = 0;
            return;
        }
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

void ir_refresh_usage(void) {
    dispatch_sync(dispatch_get_main_queue(), ^{ refreshUsage(); });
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
        if (ir_menu_at(point)) {
            reserved = YES;
            return;
        }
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
