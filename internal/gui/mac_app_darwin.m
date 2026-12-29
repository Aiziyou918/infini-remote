//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <Carbon/Carbon.h>
#import "desktop_darwin.h"
#import "mac_app_darwin.h"
#include <signal.h>
#include <unistd.h>

int ir_is_mac_app(void) {
    @autoreleasepool {
        NSBundle *bundle = NSBundle.mainBundle;
        return [bundle.bundleIdentifier isEqualToString:@"com.infini-remote.desktop"] &&
               [bundle.bundlePath.pathExtension.lowercaseString isEqualToString:@"app"];
    }
}

void ir_mac_app_error(const char *message) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
        NSAlert *alert = [NSAlert new];
        alert.messageText = @"无法启动 Infini Remote";
        alert.informativeText = [NSString stringWithUTF8String:message];
        [alert runModal];
    }
}

// Owned by the AppKit thread. The menu sends commands directly to the
// current native notice. No application URL scheme or RPC can resume a hold.
@interface IRDesktopMenu : NSObject <NSMenuDelegate>
@property(nonatomic) NSStatusItem *item;
@property(nonatomic) uintptr_t handle;
@property(nonatomic) NSInteger hold;
@property(nonatomic) BOOL input;
@property(nonatomic) BOOL tracking;
@property(nonatomic) EventHotKeyRef pauseKey;
@property(nonatomic) EventHandlerRef keyHandler;
- (void)refreshItem;
@end
static IRDesktopMenu *desktopMenu;
static const EventHotKeyID pauseKeyID = { 'IRWD', 1 };

static OSStatus pausePressed(EventHandlerCallRef next, EventRef event, void *context) {
    EventHotKeyID key;
    if (GetEventParameter(event, kEventParamDirectObject, typeEventHotKeyID, NULL, sizeof(key), NULL, &key) != noErr ||
        key.signature != pauseKeyID.signature || key.id != pauseKeyID.id)
        return eventNotHandledErr;
    ir_menu_command(desktopMenu.handle, IRMenuPause);
    return noErr;
}

@implementation IRDesktopMenu
- (void)refreshItem {
    NSString *symbol = @"display", *state = @"待命";
    if (self.hold) {
        symbol = @"pause.circle.fill";
        state = self.hold == 2 ? @"已接管" : @"已暂停";
    } else if (self.handle) {
        symbol = self.input ? @"cursorarrow.click" : @"eye";
        state = self.input ? @"控制中" : @"观察中";
    }
    NSStatusBarButton *button = self.item.button;
    button.image = [NSImage imageWithSystemSymbolName:symbol accessibilityDescription:@"Infini Remote"];
    button.imagePosition = NSImageLeft;
    button.title = self.handle ? [@" " stringByAppendingString:state] : @"";
    NSString *mode = ir_desktop_is_isolated() ? @"独立桌面" : @"当前桌面";
    button.toolTip = [NSString stringWithFormat:@"Infini Remote · %@ · %@", mode, state];
    button.accessibilityLabel = button.toolTip;
}

- (NSMenuItem *)add:(NSString *)title action:(SEL)action {
    NSMenuItem *item = [self.item.menu addItemWithTitle:title action:action keyEquivalent:@""];
    item.target = self;
    item.enabled = action != NULL;
    return item;
}

- (void)addCommand:(NSString *)title action:(enum ir_menu_action)action {
    NSMenuItem *item = [self add:title action:@selector(command:)];
    item.tag = action;
    // Never apply a click from a stale open menu to a new desktop use.
    item.representedObject = @(self.handle);
}

- (void)command:(NSMenuItem *)item {
    ir_menu_command([item.representedObject unsignedLongLongValue], (enum ir_menu_action)item.tag);
}

- (void)addPermission:(NSString *)name pane:(NSString *)pane granted:(BOOL)granted {
    NSString *label = [NSString stringWithFormat:@"%@  ·  %@…", name, granted ? @"已允许" : @"待授权"];
    NSMenuItem *item = [self add:label action:@selector(openPrivacy:)];
    item.representedObject = pane;
    item.enabled = !self.handle || self.hold;
    item.state = granted ? NSControlStateValueOn : NSControlStateValueOff;
}

- (void)openPrivacy:(NSMenuItem *)item {
    if (self.handle && !self.hold) return;
    NSString *link = [@"x-apple.systempreferences:com.apple.preference.security?" stringByAppendingString:item.representedObject];
    if (![NSWorkspace.sharedWorkspace openURL:[NSURL URLWithString:link]]) NSBeep();
}

- (void)revealApp:(id)sender {
    if (!self.handle || self.hold)
        [NSWorkspace.sharedWorkspace activateFileViewerSelectingURLs:@[NSBundle.mainBundle.bundleURL]];
}

- (void)quit:(id)sender {
    // Let cmdGUIWorker cancel Serve and remove its socket on exit.
    if (!self.handle) kill(getpid(), SIGTERM);
}

- (void)menuNeedsUpdate:(NSMenu *)menu {
    [menu removeAllItems];
    BOOL isolated = ir_desktop_is_isolated();
    [self add:isolated ? @"Infini Remote · 独立桌面" : @"Infini Remote · 当前桌面" action:NULL];
    if (!ir_desktop_session_active())
        [self add:isolated ? @"等待专用账户的独立登录" : @"当前会话不可用" action:NULL];
    else
        [self add:isolated ? @"仅操作专用账户，不接管主桌面" : @"可操作当前桌面，键鼠和焦点可能变化" action:NULL];
    [menu addItem:NSMenuItem.separatorItem];
    if (!self.handle) {
        [self add:@"待命 · 当前没有桌面任务" action:NULL];
    } else {
        if (!self.hold) {
            [self addCommand:self.pauseKey ? @"暂停控制　⌃⌥⌘P" : @"暂停控制" action:IRMenuPause];
            if (!self.pauseKey) [self add:@"暂停快捷键不可用，请使用菜单或窗口按钮" action:NULL];
        } else if (self.hold == 1) {
            [self addCommand:@"继续控制" action:IRMenuResume];
        } else {
            [self addCommand:@"交还控制" action:IRMenuReturn];
        }
        [self addCommand:@"结束本次使用" action:IRMenuEnd];
    }
    [menu addItem:NSMenuItem.separatorItem];
    [self add:self.handle && !self.hold ? @"暂停后可调整系统权限" : @"点选权限，前往「隐私与安全性」" action:NULL];
    [self addPermission:@"辅助功能 · 读取和操作控件" pane:@"Privacy_Accessibility" granted:ir_ax_trusted()];
    [self addPermission:@"输入监控 · 真实键鼠操作时让出控制" pane:@"Privacy_ListenEvent"
                 granted:(ir_input_permissions() & IR_LISTEN_PERMISSION) != 0];
    [self addPermission:@"屏幕录制 · 截图与旁观" pane:@"Privacy_ScreenCapture" granted:CGPreflightScreenCaptureAccess()];
    [self add:@"列表中没有此 App？在访达中显示…" action:@selector(revealApp:)].enabled = !self.handle || self.hold;
    [menu addItem:NSMenuItem.separatorItem];
    [self add:@"退出 Infini Remote" action:@selector(quit:)].enabled = !self.handle;
}

- (void)menuWillOpen:(NSMenu *)menu {
    self.tracking = YES;
}

- (void)menuDidClose:(NSMenu *)menu {
    self.tracking = NO;
}
@end

void ir_menu_start(void) {
    if (!ir_is_mac_app()) return;
    desktopMenu = [IRDesktopMenu new];
    desktopMenu.item = [NSStatusBar.systemStatusBar statusItemWithLength:NSVariableStatusItemLength];
    NSMenu *menu = [[NSMenu alloc] initWithTitle:@"Infini Remote"];
    menu.autoenablesItems = NO;
    menu.delegate = desktopMenu;
    desktopMenu.item.menu = menu;
    [desktopMenu refreshItem];
    EventTypeSpec spec = { kEventClassKeyboard, kEventHotKeyPressed };
    EventHandlerRef handler = NULL;
    if (InstallApplicationEventHandler(&pausePressed, 1, &spec, NULL, &handler) == noErr)
        desktopMenu.keyHandler = handler;
}

void ir_menu_update(uintptr_t handle, NSInteger hold, BOOL input) {
    if (!desktopMenu || (handle == desktopMenu.handle && hold == desktopMenu.hold && input == desktopMenu.input)) return;
    // Reserve the shortcut only for an active desktop use. It never toggles
    // back to running, even if the user holds the key or presses it twice.
    if (handle != desktopMenu.handle) {
        if (desktopMenu.pauseKey) UnregisterEventHotKey(desktopMenu.pauseKey);
        desktopMenu.pauseKey = NULL;
        EventHotKeyRef ref = NULL;
        if (handle && desktopMenu.keyHandler &&
            RegisterEventHotKey(kVK_ANSI_P, controlKey | optionKey | cmdKey, pauseKeyID,
                                GetApplicationEventTarget(), 0, &ref) == noErr)
            desktopMenu.pauseKey = ref;
    }
    desktopMenu.handle = handle;
    desktopMenu.hold = hold;
    desktopMenu.input = input;
    [desktopMenu refreshItem];
}

BOOL ir_menu_at(NSPoint point) {
    if (!desktopMenu) return NO;
    NSStatusBarButton *button = desktopMenu.item.button;
    return desktopMenu.tracking ||
           NSPointInRect(point, [button.window convertRectToScreen:[button convertRect:button.bounds toView:nil]]);
}

void ir_menu_stop(void) {
    if (!desktopMenu) return;
    if (desktopMenu.pauseKey) UnregisterEventHotKey(desktopMenu.pauseKey);
    if (desktopMenu.keyHandler) RemoveEventHandler(desktopMenu.keyHandler);
    [NSStatusBar.systemStatusBar removeStatusItem:desktopMenu.item];
    desktopMenu = nil;
}
