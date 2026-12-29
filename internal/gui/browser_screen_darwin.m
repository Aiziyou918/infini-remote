//go:build darwin && cgo

#import <AppKit/AppKit.h>
#include "desktop_darwin.h"

// NSWorkspace routes the URL without synthetic keystrokes. Its asynchronous
// completion runs on a concurrent queue, leaving AppKit free for local pause.
int ir_open_browser_url(const char *value) {
    @autoreleasepool {
        NSURL *url = [NSURL URLWithString:[NSString stringWithUTF8String:value]];
        NSString *scheme = url.scheme.lowercaseString;
        if (!url.host.length || url.user || url.password ||
            (![scheme isEqualToString:@"https"] && ![scheme isEqualToString:@"http"])) return 0;
        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        __block BOOL accepted = NO;
        if (!ir_usage_visible() || ir_screen_status() != IR_CAPTURE_OK ||
            ir_get_monitor_state() != IR_MONITOR_ACTIVE) return 0;
        [NSWorkspace.sharedWorkspace openURL:url configuration:NSWorkspaceOpenConfiguration.configuration
            completionHandler:^(NSRunningApplication *app, NSError *error) {
                accepted = app != nil && error == nil;
                dispatch_semaphore_signal(done);
            }];
        if (dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC)) != 0) return -1;
        return accepted ? 1 : -1;
    }
}
