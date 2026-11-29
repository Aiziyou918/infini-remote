//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>
#import <QuartzCore/QuartzCore.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <UniformTypeIdentifiers/UniformTypeIdentifiers.h>
#include <math.h>
#include <stdbool.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "desktop_darwin.h"

extern void irDarwinEndUsage(uintptr_t handle);

static atomic_bool noticeVisible;
static NSArray<NSPanel *> *usagePanels;

@interface IRUsageButton : NSButton
@property uintptr_t usageHandle;
@end

static void hideUsage(void) {
    atomic_store(&noticeVisible, false);
    for (NSPanel *panel in usagePanels) {
        [panel orderOut:nil];
    }
    usagePanels = nil;
}

@implementation IRUsageButton
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
    return YES;
}
- (void)endUsage:(id)sender {
    uintptr_t handle = self.usageHandle;
    hideUsage();
    irDarwinEndUsage(handle);
}
@end

void ir_run_app(void) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
        [NSApp run];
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

static NSPanel *noticePanel(NSRect frame) {
    NSPanel *panel = [[NSPanel alloc] initWithContentRect:frame
        styleMask:NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel
        backing:NSBackingStoreBuffered defer:NO];
    panel.opaque = NO;
    panel.hasShadow = NO;
    panel.hidesOnDeactivate = NO;
    panel.level = NSStatusWindowLevel;
    panel.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
                               NSWindowCollectionBehaviorFullScreenAuxiliary |
                               NSWindowCollectionBehaviorIgnoresCycle;
    return panel;
}

int ir_show_usage(uintptr_t handle) {
    __block BOOL shown = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSScreen *screen = NSScreen.screens.firstObject;
        if (screen == nil) {
            return;
        }

        NSMutableArray<NSPanel *> *panels = [NSMutableArray array];
        NSColor *border = [NSColor colorWithSRGBRed:0.24 green:0.76 blue:0.85 alpha:0.90];
        for (NSScreen *display in NSScreen.screens) {
            NSPanel *outline = noticePanel(display.frame);
            outline.backgroundColor = NSColor.clearColor;
            outline.ignoresMouseEvents = YES;
            outline.contentView.wantsLayer = YES;
            outline.contentView.layer.borderWidth = 3;
            outline.contentView.layer.borderColor = border.CGColor;
            [panels addObject:outline];
        }

        NSRect visible = screen.visibleFrame;
        NSRect frame = NSMakeRect(NSMidX(visible) - 185, NSMaxY(visible) - 52, 370, 44);
        NSPanel *banner = noticePanel(frame);
        banner.backgroundColor = [NSColor colorWithSRGBRed:0.10 green:0.16 blue:0.19 alpha:0.98];
        NSTextField *label = [NSTextField labelWithString:@"Infini Remote is observing this Mac"];
        label.frame = NSMakeRect(14, 12, 268, 20);
        label.textColor = NSColor.whiteColor;
        [banner.contentView addSubview:label];
        IRUsageButton *button = [[IRUsageButton alloc] initWithFrame:NSMakeRect(288, 9, 68, 26)];
        button.title = @"End";
        button.bezelStyle = NSBezelStyleRounded;
        button.usageHandle = handle;
        button.target = button;
        button.action = @selector(endUsage:);
        [banner.contentView addSubview:button];
        [panels addObject:banner];

        usagePanels = panels;
        for (NSPanel *panel in usagePanels) {
            [panel orderFrontRegardless];
        }
        shown = banner.visible;
        atomic_store(&noticeVisible, shown);
        if (!shown) {
            hideUsage();
        }
    });
    return shown;
}

void ir_hide_usage(void) {
    dispatch_sync(dispatch_get_main_queue(), ^{ hideUsage(); });
}

int ir_usage_visible(void) {
    return atomic_load(&noticeVisible);
}

enum ir_capture_status ir_screen_status(void) {
    @autoreleasepool {
        if (@available(macOS 14.0, *)) {
            NSDictionary *session = CFBridgingRelease(CGSessionCopyCurrentDictionary());
            NSNumber *uid = session[(__bridge NSString *)kCGSessionUserIDKey];
            NSNumber *onConsole = session[(__bridge NSString *)kCGSessionOnConsoleKey];
            NSNumber *loginDone = session[(__bridge NSString *)kCGSessionLoginDoneKey];
            if (uid == nil || uid.unsignedIntValue != geteuid() || !onConsole.boolValue ||
                !loginDone.boolValue || CGMainDisplayID() == kCGNullDirectDisplay) {
                return IR_CAPTURE_NO_SESSION;
            }
            return CGPreflightScreenCaptureAccess() ? IR_CAPTURE_OK : IR_CAPTURE_PERMISSION;
        }
        return IR_CAPTURE_UNSUPPORTED;
    }
}

static struct ir_capture_result captureFailure(NSString *message) {
    enum ir_capture_status status = ir_screen_status();
    if (status == IR_CAPTURE_OK) {
        status = IR_CAPTURE_FAILED;
    }
    return (struct ir_capture_result){.status = status, .error = strdup(message.UTF8String)};
}

API_AVAILABLE(macos(14.0))
static SCWindow *matchingWindow(NSArray<SCWindow *> *windows, NSString *title) {
    SCWindow *partial = nil;
    for (SCWindow *window in windows) {
        if (!window.isOnScreen || window.windowLayer != 0 || window.title.length == 0 ||
            window.owningApplication.processID == getpid()) {
            continue;
        }
        if ([window.title caseInsensitiveCompare:title] == NSOrderedSame) {
            return window;
        }
        if (partial == nil && [window.title rangeOfString:title options:NSCaseInsensitiveSearch].location != NSNotFound) {
            partial = window;
        }
    }
    return partial;
}

API_AVAILABLE(macos(14.0))
static struct ir_capture_result captureImage(NSString *title, int maxWidth, BOOL jpeg) {
    dispatch_semaphore_t contentReady = dispatch_semaphore_create(0);
    __block SCShareableContent *content;
    __block NSError *contentError;
    [SCShareableContent getShareableContentExcludingDesktopWindows:NO onScreenWindowsOnly:YES
        completionHandler:^(SCShareableContent *result, NSError *error) {
            content = result;
            contentError = error;
            dispatch_semaphore_signal(contentReady);
        }];
    if (dispatch_semaphore_wait(contentReady, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC)) != 0) {
        return captureFailure(@"ScreenCaptureKit timed out listing desktop content");
    }
    if (content == nil) {
        return captureFailure(contentError.localizedDescription ?: @"ScreenCaptureKit could not list desktop content");
    }

    SCContentFilter *filter;
    SCWindow *window = nil;
    CGRect bounds;
    if (title.length != 0) {
        window = matchingWindow(content.windows, title);
        if (window == nil) {
            return (struct ir_capture_result){.status = IR_CAPTURE_NOT_FOUND};
        }
        filter = [[SCContentFilter alloc] initWithDesktopIndependentWindow:window];
        bounds = window.frame;
    } else {
        SCDisplay *display = nil;
        for (SCDisplay *candidate in content.displays) {
            if (candidate.displayID == CGMainDisplayID()) {
                display = candidate;
                break;
            }
        }
        if (display == nil) {
            return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
        }
        NSMutableArray<SCRunningApplication *> *excluded = [NSMutableArray array];
        for (SCRunningApplication *app in content.applications) {
            if (app.processID == getpid()) {
                [excluded addObject:app];
            }
        }
        filter = [[SCContentFilter alloc] initWithDisplay:display excludingApplications:excluded exceptingWindows:@[]];
        bounds = display.frame;
    }

    if (CGRectIsEmpty(bounds) || !atomic_load(&noticeVisible)) {
        return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
    }
    double pixelScale = MAX(1.0, filter.pointPixelScale);
    double outputScale = MIN(pixelScale, MIN(maxWidth / bounds.size.width, 4096.0 / bounds.size.height));
    SCStreamConfiguration *config = [SCStreamConfiguration new];
    config.width = MAX(1, (NSInteger)round(bounds.size.width * outputScale));
    config.height = MAX(1, (NSInteger)round(bounds.size.height * outputScale));
    config.showsCursor = NO;
    config.ignoreShadowsSingleWindow = YES;

    dispatch_semaphore_t imageReady = dispatch_semaphore_create(0);
    __block NSData *encoded;
    __block NSError *captureError;
    __block int width, height;
    [SCScreenshotManager captureImageWithFilter:filter configuration:config
        completionHandler:^(CGImageRef image, NSError *error) {
            captureError = error;
            if (image != NULL) {
                NSMutableData *output = [NSMutableData data];
                NSString *format = jpeg ? UTTypeJPEG.identifier : UTTypePNG.identifier;
                CGImageDestinationRef destination = CGImageDestinationCreateWithData(
                    (__bridge CFMutableDataRef)output, (__bridge CFStringRef)format, 1, NULL);
                if (destination != NULL) {
                    NSDictionary *properties = jpeg ? @{(__bridge NSString *)kCGImageDestinationLossyCompressionQuality: @0.82} : @{};
                    CGImageDestinationAddImage(destination, image, (__bridge CFDictionaryRef)properties);
                    if (CGImageDestinationFinalize(destination)) {
                        width = (int)CGImageGetWidth(image);
                        height = (int)CGImageGetHeight(image);
                        encoded = output;
                    }
                    CFRelease(destination);
                }
            }
            dispatch_semaphore_signal(imageReady);
        }];
    if (dispatch_semaphore_wait(imageReady, dispatch_time(DISPATCH_TIME_NOW, 8 * NSEC_PER_SEC)) != 0) {
        return captureFailure(@"ScreenCaptureKit timed out taking a screenshot");
    }
    if (encoded.length == 0) {
        return captureFailure(captureError.localizedDescription ?: @"ScreenCaptureKit could not encode a screenshot");
    }
    if (!atomic_load(&noticeVisible) || ir_screen_status() != IR_CAPTURE_OK) {
        return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
    }

    void *data = malloc(encoded.length);
    if (data == NULL) {
        return captureFailure(@"could not allocate screenshot data");
    }
    memcpy(data, encoded.bytes, encoded.length);
    NSRect integral = CGRectIntegral(bounds);
    return (struct ir_capture_result){
        .status = IR_CAPTURE_OK, .data = data, .size = encoded.length,
        .x = (int)integral.origin.x, .y = (int)integral.origin.y,
        .width = (int)integral.size.width, .height = (int)integral.size.height,
        .image_width = width, .image_height = height, .scale = pixelScale,
        .window_id = window.windowID, .window_pid = window.owningApplication.processID,
        .title = window == nil ? NULL : strdup(window.title.UTF8String),
    };
}

struct ir_capture_result ir_capture(const char *title, int max_width, int jpeg) {
    @autoreleasepool {
        enum ir_capture_status status = ir_screen_status();
        if (status != IR_CAPTURE_OK) {
            return (struct ir_capture_result){.status = status};
        }
        if (@available(macOS 14.0, *)) {
            NSString *windowTitle = [NSString stringWithUTF8String:title];
            if (windowTitle == nil) {
                return captureFailure(@"window title is not valid UTF-8");
            }
            return captureImage(windowTitle, max_width, jpeg != 0);
        }
        return (struct ir_capture_result){.status = IR_CAPTURE_UNSUPPORTED};
    }
}

void ir_capture_free(struct ir_capture_result result) {
    free(result.error);
    free(result.title);
    free(result.data);
}
