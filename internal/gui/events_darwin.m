//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#include <unistd.h>
#include "desktop_darwin.h"

extern void irDarwinDesktopChanged(uintptr_t handle);

// AX callbacks run on the main loop. Serialize workspace deliveries and
// detachment there too, so no callback can use a retired Go handle.
@interface IRDesktopWatch : NSObject
@property(nonatomic) uintptr_t handle;
@property(nonatomic) AXObserverRef observer;
@property(nonatomic) NSNotificationCenter *workspace;
@end

@implementation IRDesktopWatch
- (void)signal {
    if (self.handle) irDarwinDesktopChanged(self.handle);
}
- (void)workspaceChanged:(NSNotification *)note {
    dispatch_async(dispatch_get_main_queue(), ^{ [self signal]; });
}
@end

static void changed(AXObserverRef observer, AXUIElementRef element, CFStringRef name, void *context) {
    [(__bridge IRDesktopWatch *)context signal];
}

// Registration can message another process. Keep it off the AppKit thread
// and give up promptly if the target is slow or has no AX support.
static void watchApplication(IRDesktopWatch *watch, pid_t pid) {
    if (pid <= 0 || pid == getpid() || !AXIsProcessTrusted()) return;
    AXObserverRef observer = NULL;
    if (AXObserverCreate(pid, changed, &observer) != kAXErrorSuccess) return;
    AXUIElementRef app = AXUIElementCreateApplication(pid);
    const CFStringRef names[] = {
        kAXValueChangedNotification, kAXFocusedUIElementChangedNotification,
        kAXWindowCreatedNotification, kAXFocusedWindowChangedNotification,
        kAXTitleChangedNotification, kAXLayoutChangedNotification,
        kAXMenuOpenedNotification, kAXSheetCreatedNotification, kAXSelectedChildrenChangedNotification
    };
    BOOL registered = NO;
    CFAbsoluteTime deadline = CFAbsoluteTimeGetCurrent() + 0.015;
    for (size_t i = 0; i < sizeof(names)/sizeof(names[0]); i++) {
        double left = deadline - CFAbsoluteTimeGetCurrent();
        if (left <= 0 || AXUIElementSetMessagingTimeout(app, left) != kAXErrorSuccess) break;
        AXError status = AXObserverAddNotification(observer, app, names[i], (__bridge void *)watch);
        if (status == kAXErrorSuccess) registered = YES;
        else if (status != kAXErrorNotificationUnsupported) break;
    }
    CFRelease(app);
    if (!registered) {
        CFRelease(observer);
        return;
    }
    watch.observer = observer;
    CFRunLoopAddSource(CFRunLoopGetMain(), AXObserverGetRunLoopSource(observer), kCFRunLoopCommonModes);
}

void *ir_watch_desktop_changes(int pid, uintptr_t handle) {
    @autoreleasepool {
        if (!ir_usage_active()) return NULL;
        IRDesktopWatch *watch = [IRDesktopWatch new];
        watch.handle = handle;
        if (pid == 0) {
            // A wait for a missing window has no target application yet.
            dispatch_sync(dispatch_get_main_queue(), ^{
                watch.workspace = NSWorkspace.sharedWorkspace.notificationCenter;
                for (NSString *name in @[NSWorkspaceDidLaunchApplicationNotification, NSWorkspaceDidActivateApplicationNotification]) {
                    [watch.workspace addObserver:watch selector:@selector(workspaceChanged:) name:name object:nil];
                }
            });
            pid = ir_frontmost_pid();
        }
        watchApplication(watch, pid);
        if (!watch.observer && !watch.workspace) return NULL;
        return (void *)CFBridgingRetain(watch);
    }
}

void ir_stop_desktop_changes(void *context) {
    @autoreleasepool {
        IRDesktopWatch *watch = CFBridgingRelease(context);
        dispatch_sync(dispatch_get_main_queue(), ^{
            watch.handle = 0;
            [watch.workspace removeObserver:watch];
            if (watch.observer) {
                CFRunLoopRemoveSource(CFRunLoopGetMain(), AXObserverGetRunLoopSource(watch.observer), kCFRunLoopCommonModes);
            }
        });
        // Releasing the observer unregisters its AX notifications.
        if (watch.observer) CFRelease(watch.observer);
    }
}
