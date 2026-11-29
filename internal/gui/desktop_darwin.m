//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <UniformTypeIdentifiers/UniformTypeIdentifiers.h>
#include <math.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "desktop_darwin.h"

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
static struct ir_target_window targetWindow(SCWindow *window) {
    CGRect frame = CGRectIntegral(window.frame);
    return (struct ir_target_window){
        .id = window.windowID, .pid = window.owningApplication.processID,
        .x = (int)frame.origin.x, .y = (int)frame.origin.y,
        .width = (int)frame.size.width, .height = (int)frame.size.height,
    };
}

API_AVAILABLE(macos(14.0))
static SCWindow *matchingWindow(NSArray<SCWindow *> *windows, NSString *title) {
    SCWindow *best = nil;
    int bestMatch = -1;
    for (SCWindow *window in windows) {
        if (window.windowLayer != 0 || window.title.length == 0 ||
            window.owningApplication.processID == getpid()) {
            continue;
        }
        BOOL exact = [window.title caseInsensitiveCompare:title] == NSOrderedSame;
        if (!exact && [window.title rangeOfString:title options:NSCaseInsensitiveSearch].location == NSNotFound) {
            continue;
        }
        int rank = (exact ? 2 : 0) + (window.isOnScreen ? 1 : 0);
        if (rank <= bestMatch) {
            continue;
        }
        if (!window.isOnScreen && !ir_window_minimized(targetWindow(window), window.title.UTF8String)) {
            continue;
        }
        best = window;
        bestMatch = rank;
    }
    return best;
}

API_AVAILABLE(macos(14.0))
static SCWindow *foregroundWindow(NSArray<SCWindow *> *windows, CGRect display) {
    __block pid_t front;
    dispatch_sync(dispatch_get_main_queue(), ^{
        front = NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier;
    });
    if (front <= 0 || front == getpid()) {
        return nil;
    }
    NSArray *ordered = CFBridgingRelease(CGWindowListCopyWindowInfo(
        kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
    for (NSDictionary *info in ordered) {
        if ([info[(__bridge NSString *)kCGWindowOwnerPID] intValue] != front ||
            [info[(__bridge NSString *)kCGWindowLayer] intValue] != 0) {
            continue;
        }
        uint32_t number = [info[(__bridge NSString *)kCGWindowNumber] unsignedIntValue];
        for (SCWindow *window in windows) {
            if (window.windowID == number && window.title.length != 0 && CGRectIntersectsRect(window.frame, display)) {
                return window;
            }
        }
    }
    return nil;
}

API_AVAILABLE(macos(14.0))
static void takeScreenshot(SCContentFilter *filter, size_t width, size_t height,
                           void (^complete)(CGImageRef, NSError *)) {
    SCStreamConfiguration *config = [SCStreamConfiguration new];
    config.width = width;
    config.height = height;
    config.showsCursor = NO;
    config.ignoreShadowsSingleWindow = YES;
    [SCScreenshotManager captureImageWithFilter:filter configuration:config completionHandler:complete];
}

static CGRect desktopTile(CGRect display, CGRect desktop, double scale, size_t height) {
    double left = round((CGRectGetMinX(display) - CGRectGetMinX(desktop)) * scale);
    double right = round((CGRectGetMaxX(display) - CGRectGetMinX(desktop)) * scale);
    double top = round((CGRectGetMinY(display) - CGRectGetMinY(desktop)) * scale);
    double bottom = round((CGRectGetMaxY(display) - CGRectGetMinY(desktop)) * scale);
    return CGRectMake(left, height - bottom, MAX(1, right - left), MAX(1, bottom - top));
}

API_AVAILABLE(macos(14.0))
static id captureTiles(NSArray<SCContentFilter *> *filters, NSArray<NSValue *> *tiles,
                       size_t width, size_t height, NSString **failure) {
    NSMutableArray *images = [NSMutableArray arrayWithCapacity:filters.count];
    for (NSUInteger i = 0; i < filters.count; i++) {
        [images addObject:NSNull.null];
    }
    dispatch_group_t ready = dispatch_group_create();
    __block NSError *captureError;
    for (NSUInteger i = 0; i < filters.count; i++) {
        CGRect tile = tiles[i].rectValue;
        dispatch_group_enter(ready);
        takeScreenshot(filters[i], (size_t)tile.size.width, (size_t)tile.size.height, ^(CGImageRef image, NSError *error) {
            @synchronized (images) {
                if (image != NULL) {
                    images[i] = (__bridge id)image;
                } else if (captureError == nil) {
                    captureError = error;
                }
            }
            dispatch_group_leave(ready);
        });
    }
    if (dispatch_group_wait(ready, dispatch_time(DISPATCH_TIME_NOW, 8 * NSEC_PER_SEC)) != 0) {
        *failure = @"ScreenCaptureKit timed out taking a screenshot";
        return nil;
    }
    if ([images containsObject:NSNull.null]) {
        *failure = captureError.localizedDescription ?: @"ScreenCaptureKit could not capture every requested display or window";
        return nil;
    }
    if (images.count == 1) {
        return images[0];
    }
    CGColorSpaceRef color = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
    CGContextRef context = color == NULL ? NULL : CGBitmapContextCreate(NULL, width, height, 8, 0, color,
                                                                       (CGBitmapInfo)kCGImageAlphaNoneSkipLast);
    if (color != NULL) CGColorSpaceRelease(color);
    if (context == NULL) {
        *failure = @"could not allocate the combined macOS desktop image";
        return nil;
    }
    CGContextSetRGBFillColor(context, 0, 0, 0, 1);
    CGContextFillRect(context, CGRectMake(0, 0, width, height));
    for (NSUInteger i = 0; i < images.count; i++) {
        CGContextDrawImage(context, tiles[i].rectValue, (__bridge CGImageRef)images[i]);
    }
    id image = CFBridgingRelease(CGBitmapContextCreateImage(context));
    CGContextRelease(context);
    if (image == nil) *failure = @"could not render the combined macOS desktop image";
    return image;
}

static NSData *encodeScreenshot(CGImageRef image, BOOL jpeg) {
    NSMutableData *output = [NSMutableData data];
    NSString *format = jpeg ? UTTypeJPEG.identifier : UTTypePNG.identifier;
    CGImageDestinationRef destination = CGImageDestinationCreateWithData(
        (__bridge CFMutableDataRef)output, (__bridge CFStringRef)format, 1, NULL);
    if (destination == NULL) return nil;
    NSDictionary *properties = jpeg ? @{(__bridge NSString *)kCGImageDestinationLossyCompressionQuality: @0.82} : @{};
    CGImageDestinationAddImage(destination, image, (__bridge CFDictionaryRef)properties);
    BOOL encoded = CGImageDestinationFinalize(destination);
    CFRelease(destination);
    return encoded ? output : nil;
}

API_AVAILABLE(macos(14.0))
static struct ir_capture_result captureImage(NSString *title, int maxWidth, BOOL jpeg) {
    dispatch_semaphore_t contentReady = dispatch_semaphore_create(0);
    __block SCShareableContent *content;
    __block NSError *contentError;
    [SCShareableContent getShareableContentExcludingDesktopWindows:NO onScreenWindowsOnly:title.length == 0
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

    NSMutableArray<SCContentFilter *> *filters = [NSMutableArray array];
    NSMutableArray<NSValue *> *frames = [NSMutableArray array];
    SCWindow *window = nil;
    CGRect bounds = CGRectNull;
    NSArray<SCDisplay *> *displays = @[];
    if (title.length != 0) {
        window = matchingWindow(content.windows, title);
        if (window == nil) {
            return (struct ir_capture_result){.status = IR_CAPTURE_NOT_FOUND};
        }
        if (!window.isOnScreen) {
            struct ir_target_window target = targetWindow(window);
            return (struct ir_capture_result){
                .status = IR_CAPTURE_OK, .window_id = target.id, .window_pid = target.pid,
                .window_x = target.x, .window_y = target.y, .window_width = target.width,
                .window_height = target.height, .window_minimized = 1,
                .title = strdup(window.title.UTF8String),
            };
        }
        [filters addObject:[[SCContentFilter alloc] initWithDesktopIndependentWindow:window]];
        bounds = CGRectIntegral(window.frame);
        [frames addObject:[NSValue valueWithRect:bounds]];
    } else {
        NSMutableArray<SCRunningApplication *> *excluded = [NSMutableArray array];
        for (SCRunningApplication *app in content.applications) {
            if (app.processID == getpid()) {
                [excluded addObject:app];
            }
        }
        displays = content.displays;
        for (SCDisplay *display in displays) {
            CGRect frame = CGRectIntegral(display.frame);
            if (CGRectIsEmpty(frame)) continue;
            NSValue *value = [NSValue valueWithRect:frame];
            if ([frames containsObject:value]) continue;
            [frames addObject:value];
            [filters addObject:[[SCContentFilter alloc] initWithDisplay:display excludingApplications:excluded exceptingWindows:@[]]];
            bounds = CGRectUnion(bounds, frame);
        }
        window = foregroundWindow(content.windows, bounds);
    }

    if (filters.count == 0 || CGRectIsEmpty(bounds) || !ir_usage_active()) {
        return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
    }
    double pixelScale = 1.0;
    for (SCContentFilter *filter in filters) pixelScale = MAX(pixelScale, filter.pointPixelScale);
    double outputScale = MIN(pixelScale, MIN(maxWidth / bounds.size.width, 4096.0 / bounds.size.height));
    size_t width = MAX(1, round(bounds.size.width * outputScale));
    size_t height = MAX(1, round(bounds.size.height * outputScale));
    NSMutableArray<NSValue *> *tiles = [NSMutableArray arrayWithCapacity:frames.count];
    for (NSValue *frame in frames) {
        [tiles addObject:[NSValue valueWithRect:desktopTile(frame.rectValue, bounds, outputScale, height)]];
    }
    NSString *failure = nil;
    id screenshot = captureTiles(filters, tiles, width, height, &failure);
    if (screenshot == nil) return captureFailure(failure);
    CGImageRef image = (__bridge CGImageRef)screenshot;
    NSData *encoded = encodeScreenshot(image, jpeg);
    if (encoded.length == 0) {
        return captureFailure(@"ScreenCaptureKit could not encode a screenshot");
    }
    if (!ir_usage_active() || ir_screen_status() != IR_CAPTURE_OK) {
        return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
    }

    void *data = malloc(encoded.length);
    if (data == NULL) {
        return captureFailure(@"could not allocate screenshot data");
    }
    memcpy(data, encoded.bytes, encoded.length);
    struct ir_target_window target = window == nil ? (struct ir_target_window){0} : targetWindow(window);
    return (struct ir_capture_result){
        .status = IR_CAPTURE_OK, .data = data, .size = encoded.length,
        .x = (int)bounds.origin.x, .y = (int)bounds.origin.y,
        .width = (int)bounds.size.width, .height = (int)bounds.size.height,
        .image_width = (int)CGImageGetWidth(image), .image_height = (int)CGImageGetHeight(image), .scale = pixelScale,
        .window_id = target.id, .window_pid = target.pid,
        .window_x = target.x, .window_y = target.y, .window_width = target.width, .window_height = target.height,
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
