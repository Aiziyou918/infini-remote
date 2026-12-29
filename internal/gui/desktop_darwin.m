//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <SystemConfiguration/SystemConfiguration.h>
#import <UniformTypeIdentifiers/UniformTypeIdentifiers.h>
#include <math.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
#include "desktop_darwin.h"

// Each worker belongs to one Aqua login. A Space, a second monitor, or a
// background user with no active console must never qualify for isolation.
static atomic_bool allowShared;
static atomic_uint_fast64_t desktopGeneration;

void ir_set_shared_desktop(int enabled) { atomic_store(&allowShared, enabled != 0); }
int ir_desktop_is_isolated(void) { return !atomic_load(&allowShared); }
uint64_t ir_desktop_generation(void) { return atomic_load(&desktopGeneration); }
void ir_desktop_changed(void) { atomic_fetch_add(&desktopGeneration, 1); }

static BOOL separateConsole(uid_t worker) {
    // SystemConfiguration reports the primary console only. Check its device
    // owner too: during a login transition the two sources may disagree.
    uid_t primary = (uid_t)-1;
    CFStringRef name = SCDynamicStoreCopyConsoleUser(NULL, &primary, NULL);
    if (!name) return NO;
    CFRelease(name);
    struct stat console;
    return worker >= 501 && worker != (uid_t)-1 && primary >= 501 && primary != (uid_t)-1 &&
           worker != primary && stat("/dev/console", &console) == 0 && console.st_uid == primary;
}

int ir_desktop_session_active(void) {
    @autoreleasepool {
        NSDictionary *session = CFBridgingRelease(CGSessionCopyCurrentDictionary());
        NSNumber *uid = session[(__bridge NSString *)kCGSessionUserIDKey];
        NSNumber *onConsole = session[(__bridge NSString *)kCGSessionOnConsoleKey];
        NSNumber *loginDone = session[(__bridge NSString *)kCGSessionLoginDoneKey];
        NSNumber *locked = session[@"CGSSessionScreenIsLocked"];
        uid_t worker = geteuid();
        CGDirectDisplayID display = CGMainDisplayID();
        if (!uid || uid.unsignedIntValue != worker || !onConsole.boolValue || !loginDone.boolValue ||
            locked.boolValue || display == kCGNullDirectDisplay) return NO;
        if (!ir_desktop_is_isolated()) return YES;
        return getuid() == worker && CGDisplayIsActive(display) && separateConsole(worker);
    }
}

enum ir_capture_status ir_screen_status(void) {
    @autoreleasepool {
        if (@available(macOS 14.0, *)) {
            if (!ir_desktop_session_active()) return IR_CAPTURE_NO_SESSION;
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
static void setDesktopBounds(struct ir_capture_result *capture, NSArray<SCDisplay *> *displays) {
    CGRect desktop = CGRectNull;
    for (SCDisplay *display in displays) {
        if (!CGRectIsEmpty(display.frame)) desktop = CGRectUnion(desktop, CGRectIntegral(display.frame));
    }
    if (CGRectIsEmpty(desktop)) return;
    capture->x = (int)desktop.origin.x;
    capture->y = (int)desktop.origin.y;
    capture->width = (int)desktop.size.width;
    capture->height = (int)desktop.size.height;
}

static double minimizedWindowScale(struct ir_capture_result capture) {
    __block double scale = 1.0;
    CGRect window = CGRectMake(capture.window_x, capture.window_y, capture.window_width, capture.window_height);
    dispatch_sync(dispatch_get_main_queue(), ^{
        double largest = 0;
        for (NSScreen *screen in NSScreen.screens) {
            NSNumber *number = screen.deviceDescription[@"NSScreenNumber"];
            if (number == nil) continue;
            CGRect display = CGDisplayBounds(number.unsignedIntValue);
            CGRect overlap = CGRectIntersection(display, window);
            double area = CGRectIsEmpty(overlap) ? 0 : overlap.size.width * overlap.size.height;
            if (area > largest || (largest == 0 && number.unsignedIntValue == CGMainDisplayID())) {
                largest = area;
                scale = screen.backingScaleFactor;
            }
        }
    });
    return scale;
}

API_AVAILABLE(macos(14.0))
static SCWindow *matchingWindow(NSArray<SCWindow *> *windows, NSString *title) {
    SCWindow *best = nil;
    int bestMatch = -1;
    for (SCWindow *window in windows) {
        if (!window.isOnScreen || window.windowLayer != 0 || window.title.length == 0 ||
            window.owningApplication.processID == getpid()) {
            continue;
        }
        BOOL exact = [window.title caseInsensitiveCompare:title] == NSOrderedSame;
        if (!exact && [window.title rangeOfString:title options:NSCaseInsensitiveSearch].location == NSNotFound) {
            continue;
        }
        int rank = exact ? 2 : 1;
        if (rank <= bestMatch) {
            continue;
        }
        best = window;
        bestMatch = rank;
    }
    return best;
}

API_AVAILABLE(macos(14.0))
static struct ir_desktop_window *desktopWindows(NSArray<NSDictionary *> *ordered, NSArray<SCWindow *> *windows,
                                               CGRect bounds, size_t *count) {
    if (ordered.count == 0) return NULL;
    struct ir_desktop_window *targets = calloc(ordered.count, sizeof(*targets));
    if (targets == NULL) return NULL;
    NSMutableDictionary<NSNumber *, NSString *> *titles = [NSMutableDictionary dictionary];
    for (SCWindow *window in windows) {
        if (window.title != nil) titles[@(window.windowID)] = window.title;
    }
    for (NSDictionary *info in ordered) {
        pid_t pid = [info[(__bridge NSString *)kCGWindowOwnerPID] intValue];
        NSNumber *number = info[(__bridge NSString *)kCGWindowNumber];
        if (pid <= 0 || pid == getpid() || number.unsignedIntValue == 0 ||
            [info[(__bridge NSString *)kCGWindowLayer] intValue] != 0 ||
            [info[(__bridge NSString *)kCGWindowAlpha] doubleValue] <= 0.01) continue;
        CGRect frame;
        NSDictionary *geometry = info[(__bridge NSString *)kCGWindowBounds];
        if (geometry == nil || !CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)geometry, &frame) ||
            CGRectIsEmpty(frame) || !CGRectIntersectsRect(frame, bounds)) continue;
        frame = CGRectIntegral(frame);
        NSString *title = titles[number] ?: info[(__bridge NSString *)kCGWindowName];
        struct ir_desktop_window *entry = &targets[(*count)++];
        entry->target = (struct ir_target_window){
            .id = number.unsignedIntValue, .pid = pid, .x = (int)frame.origin.x, .y = (int)frame.origin.y,
            .width = (int)frame.size.width, .height = (int)frame.size.height,
        };
        entry->title = strdup(title.UTF8String ?: "");
    }
    return targets;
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

static NSData *encodeScreenshot(CGImageRef image, int quality) {
    NSMutableData *output = [NSMutableData data];
    NSString *format = quality ? UTTypeJPEG.identifier : UTTypePNG.identifier;
    CGImageDestinationRef destination = CGImageDestinationCreateWithData(
        (__bridge CFMutableDataRef)output, (__bridge CFStringRef)format, 1, NULL);
    if (destination == NULL) return nil;
    NSDictionary *properties = quality ?
        @{(__bridge NSString *)kCGImageDestinationLossyCompressionQuality: @(quality / 100.0)} : @{};
    CGImageDestinationAddImage(destination, image, (__bridge CFDictionaryRef)properties);
    BOOL encoded = CGImageDestinationFinalize(destination);
    CFRelease(destination);
    return encoded ? output : nil;
}

API_AVAILABLE(macos(14.0))
static SCShareableContent *listShareableContent(dispatch_time_t deadline, NSString **failure) {
    dispatch_semaphore_t contentReady = dispatch_semaphore_create(0);
    __block SCShareableContent *content;
    __block NSError *contentError;
    [SCShareableContent getShareableContentExcludingDesktopWindows:NO onScreenWindowsOnly:YES
        completionHandler:^(SCShareableContent *result, NSError *error) {
            content = result;
            contentError = error;
            dispatch_semaphore_signal(contentReady);
        }];
    if (dispatch_semaphore_wait(contentReady, deadline) != 0) {
        *failure = @"ScreenCaptureKit timed out listing desktop content";
        return nil;
    }
    if (content == nil) {
        *failure = contentError.localizedDescription ?: @"ScreenCaptureKit could not list desktop content";
    }
    return content;
}

API_AVAILABLE(macos(14.0))
static struct ir_capture_result captureImage(NSString *title, int maxWidth, int quality, size_t byteLimit) {
    NSString *failure = nil;
    SCShareableContent *content = listShareableContent(dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC), &failure);
    if (content == nil) return captureFailure(failure);

    NSMutableSet<NSNumber *> *excludedIDs = nil;
    NSMutableArray<SCContentFilter *> *filters = [NSMutableArray array];
    NSMutableArray<NSValue *> *frames = [NSMutableArray array];
    SCWindow *window = nil;
    CGRect bounds = CGRectNull;
    NSArray<NSDictionary *> *ordered = nil;
    pid_t foreground = 0;
    if (title.length != 0) {
        window = matchingWindow(content.windows, title);
        if (window == nil || [window.title caseInsensitiveCompare:title] != NSOrderedSame) {
            struct ir_capture_result minimized;
            if (ir_find_minimized_window(title.UTF8String, window != nil, &minimized)) {
                if (!ir_usage_active() || ir_screen_status() != IR_CAPTURE_OK) {
                    ir_capture_free(minimized);
                    return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};
                }
                setDesktopBounds(&minimized, content.displays);
                minimized.scale = minimizedWindowScale(minimized);
                return minimized;
            }
        }
        if (window == nil) {
            return (struct ir_capture_result){.status = IR_CAPTURE_NOT_FOUND};
        }
        [filters addObject:[[SCContentFilter alloc] initWithDesktopIndependentWindow:window]];
        bounds = CGRectIntegral(window.frame);
        [frames addObject:[NSValue valueWithRect:bounds]];
    } else {
        excludedIDs = [NSMutableSet set];
        NSMutableArray<SCWindow *> *excluded = [NSMutableArray array];
        NSTimeInterval deadline = NSProcessInfo.processInfo.systemUptime + 0.25;
        for (;;) {
            NSSet *noticeIDs = ir_usage_window_ids();
            [excluded removeAllObjects];
            [excludedIDs removeAllObjects];
            for (SCWindow *candidate in content.windows) {
                NSNumber *number = @(candidate.windowID);
                if (candidate.owningApplication.processID == getpid() || [noticeIDs containsObject:number]) {
                    [excluded addObject:candidate];
                    [excludedIDs addObject:number];
                }
            }
            if ([noticeIDs isSubsetOfSet:excludedIDs] && (noticeIDs.count > 0 || !ir_usage_visible())) break;
            if (!ir_usage_active()) return (struct ir_capture_result){.status = IR_CAPTURE_NO_SESSION};

            // Newly ordered panels can be drawn before ScreenCaptureKit lists them.
            NSTimeInterval remaining = deadline - NSProcessInfo.processInfo.systemUptime;
            if (remaining > 0) usleep((useconds_t)(MIN(remaining, 0.015) * 1000000));
            remaining = deadline - NSProcessInfo.processInfo.systemUptime;
            if (remaining <= 0) return captureFailure(@"the macOS desktop notice could not be excluded from the screenshot. Retry the observation");
            content = listShareableContent(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(remaining * NSEC_PER_SEC)), &failure);
            if (content == nil) return captureFailure(failure);
        }
        for (SCDisplay *display in content.displays) {
            CGRect frame = CGRectIntegral(display.frame);
            if (CGRectIsEmpty(frame)) continue;
            NSValue *value = [NSValue valueWithRect:frame];
            if ([frames containsObject:value]) continue;
            [frames addObject:value];
            [filters addObject:[[SCContentFilter alloc] initWithDisplay:display excludingWindows:excluded]];
            bounds = CGRectUnion(bounds, frame);
        }
        foreground = ir_frontmost_pid();
        ordered = CFBridgingRelease(CGWindowListCopyWindowInfo(
            kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
        if (ordered == nil) return captureFailure(@"could not list the macOS desktop windows");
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
    id screenshot = captureTiles(filters, tiles, width, height, &failure);
    if (screenshot == nil) return captureFailure(failure);
    if (excludedIDs != nil && ![ir_usage_window_ids() isSubsetOfSet:excludedIDs]) {
        return captureFailure(@"the macOS desktop notice changed during screenshot capture. Retry the observation");
    }
    CGImageRef image = (__bridge CGImageRef)screenshot;
    NSData *encoded = encodeScreenshot(image, quality);
    while (quality && byteLimit && encoded.length > byteLimit) {
        // Match the inline quality steps in screenshot.go. If even the last
        // JPEG is too large, pass the original frame as PNG for resizing.
        quality = quality > 50 ? MAX(50, quality - 25) : 0;
        encoded = encodeScreenshot(image, quality);
    }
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
    size_t windowCount = 0;
    struct ir_desktop_window *desktop = desktopWindows(ordered, content.windows, bounds, &windowCount);
    if (ordered.count != 0 && desktop == NULL) {
        free(data);
        return captureFailure(@"could not store the macOS desktop window layout");
    }
    struct ir_target_window target = window == nil ? (struct ir_target_window){0} : targetWindow(window);
    const char *targetTitle = window.title.UTF8String;
    for (size_t i = 0; i < windowCount; i++) {
        if (desktop[i].target.pid != foreground) continue;
        target = desktop[i].target;
        targetTitle = desktop[i].title;
        break;
    }
    struct ir_capture_result result = {
        .status = IR_CAPTURE_OK, .data = data, .size = encoded.length, .jpeg_quality = quality,
        .x = (int)bounds.origin.x, .y = (int)bounds.origin.y,
        .width = (int)bounds.size.width, .height = (int)bounds.size.height,
        .image_width = (int)CGImageGetWidth(image), .image_height = (int)CGImageGetHeight(image), .scale = pixelScale,
        .window_id = target.id, .window_pid = target.pid,
        .window_x = target.x, .window_y = target.y, .window_width = target.width, .window_height = target.height,
        .title = targetTitle == NULL ? NULL : strdup(targetTitle),
        .desktop_windows = desktop, .desktop_window_count = windowCount,
    };
    if (window != nil) setDesktopBounds(&result, content.displays);
    return result;
}

struct ir_capture_result ir_capture(const char *title, int max_width, int jpeg_quality, size_t byte_limit) {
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
            return captureImage(windowTitle, max_width, jpeg_quality, byte_limit);
        }
        return (struct ir_capture_result){.status = IR_CAPTURE_UNSUPPORTED};
    }
}

void ir_capture_free(struct ir_capture_result result) {
    free(result.error);
    free(result.title);
    free(result.data);
    for (size_t i = 0; i < result.desktop_window_count; i++) free(result.desktop_windows[i].title);
    free(result.desktop_windows);
}
