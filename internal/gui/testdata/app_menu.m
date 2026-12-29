// Build inside a temporary app bundle. Exercise AppKit in memory without
// creating a visible status item, registering a hotkey or accessing a desktop.
#import <AppKit/AppKit.h>
#import <Carbon/Carbon.h>
#include <assert.h>
#define CGPreflightScreenCaptureAccess() 0
#import "../mac_app_darwin.m"
#import "../desktop_overlay_darwin.m"

static BOOL isolated = YES;
static BOOL available = NO;
static int held, clicks, ends;
static uint64_t version = 1;

int ir_desktop_is_isolated(void) { return isolated; }
int ir_desktop_session_active(void) { return available; }
int ir_input_permissions(void) { return IR_LISTEN_PERMISSION; }
int ir_ax_trusted(void) { return YES; }
void ir_desktop_changed(void) {}
CGRect ir_visible_window_bounds(uint32_t window_id, int pid) { return CGRectNull; }
void irDarwinEndUsage(uintptr_t handle) { assert(handle == 5); ends++; }
void irDarwinNoticeCommand(uintptr_t handle, int button) {
    assert(handle == 5 && (button == 2 || button == 3));
    held = held == button - 1 ? 0 : button - 1;
    version++;
    clicks++;
}
void irDarwinRefreshNotice(uintptr_t handle, uint64_t previous) {
    ir_update_usage("test", NULL, 0, version, 0, held, -1, -1, 0, 0);
}

@interface MockStatus : NSObject
@property(nonatomic) NSMenu *menu;
@property(nonatomic) NSStatusBarButton *button;
@end
@implementation MockStatus
@end

@interface MockNotice : IRNoticeView
@end
@implementation MockNotice
- (void)refresh {}
@end

int main(void) {
    @autoreleasepool {
        assert(ir_is_mac_app());
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
        desktopMenu = [IRDesktopMenu new];
        NSMenu *menu = [[NSMenu alloc] initWithTitle:@"Infini Remote"];
        MockStatus *item = [MockStatus new];
        item.menu = menu;
        desktopMenu.item = (NSStatusItem *)item;
        menu.autoenablesItems = NO;
        [desktopMenu menuNeedsUpdate:menu];
        assert([menu itemWithTitle:@"Infini Remote · 独立桌面"]);
        assert([menu itemWithTitle:@"等待专用账户的独立登录"]);
        assert([menu itemWithTitle:@"待命 · 当前没有桌面任务"]);
        assert([menu itemWithTitle:@"屏幕录制 · 截图与旁观  ·  待授权…"].enabled);
        assert([menu itemWithTitle:@"辅助功能 · 读取和操作控件  ·  已允许…"].state == NSControlStateValueOn);

        isolated = NO;
        available = YES;
        usageHandle = 5;
        notice = [MockNotice new];
        refreshUsage();
        [desktopMenu menuNeedsUpdate:menu];
        assert([menu itemWithTitle:@"Infini Remote · 当前桌面"]);
        assert(![menu itemWithTitle:@"退出 Infini Remote"].enabled);
        assert(![menu itemWithTitle:@"屏幕录制 · 截图与旁观  ·  待授权…"].enabled);
        [desktopMenu menuWillOpen:menu];
        assert(ir_menu_at(NSMakePoint(200, 200)));
        [desktopMenu menuDidClose:menu];
        NSMenuItem *pause = [menu itemWithTitle:@"暂停控制"];
        assert(pause.enabled);
        assert([menu itemWithTitle:@"暂停快捷键不可用，请使用菜单或窗口按钮"]);
        ir_menu_command(4, IRMenuPause);
        assert(!clicks);

        // Deliver two simulated presses directly to the handler. The stale
        // menu action must not undo the hold or return a takeover.
        EventRef event;
        assert(CreateEvent(NULL, kEventClassKeyboard, kEventHotKeyPressed, 0, kEventAttributeNone, &event) == noErr);
        SetEventParameter(event, kEventParamDirectObject, typeEventHotKeyID, sizeof(pauseKeyID), &pauseKeyID);
        assert(pausePressed(NULL, event, NULL) == noErr);
        assert(pausePressed(NULL, event, NULL) == noErr);
        ReleaseEvent(event);
        assert(clicks == 1 && held == 1);
        [desktopMenu command:pause];
        assert(clicks == 1 && held == 1);
        [desktopMenu menuNeedsUpdate:menu];
        NSMenuItem *resume = [menu itemWithTitle:@"继续控制"];
        assert(resume.enabled);
        [desktopMenu command:resume];
        [desktopMenu command:resume];
        assert(clicks == 2 && held == 0);
        held = 2;
        version++;
        refreshUsage();
        [desktopMenu menuNeedsUpdate:menu];
        [desktopMenu command:resume];
        assert(clicks == 2 && held == 2);
        NSMenuItem *giveback = [menu itemWithTitle:@"交还控制"];
        assert(giveback.enabled);
        [desktopMenu command:giveback];
        assert(clicks == 3 && held == 0);
        [desktopMenu command:[menu itemWithTitle:@"结束本次使用"]];
        assert(ends == 1 && !usageHandle && !desktopMenu.handle);
        [desktopMenu command:pause];
        assert(clicks == 3);
    }
}
