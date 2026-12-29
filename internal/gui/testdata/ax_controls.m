// Exercise the production AX traversal without opening apps or granting
// Accessibility permission. Each dictionary stands in for one AXUIElement.
#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#include <assert.h>

static int batches, singles, values;
static AXError batchStatus;

static id attributeError(AXError error) {
    return CFBridgingRelease(AXValueCreate(kAXValueTypeAXError, &error));
}

static AXError readBatch(AXUIElementRef item, CFArrayRef keys, AXCopyMultipleAttributeOptions options, CFArrayRef *out) {
    batches++;
    if (batchStatus != kAXErrorSuccess) return batchStatus;
    assert(options == 0);
    NSMutableArray *result = [NSMutableArray array];
    for (NSString *key in (__bridge NSArray *)keys) {
        assert(![key isEqual:@"AXValue"]);
        id value = ((__bridge NSDictionary *)item)[key];
        [result addObject:value ?: attributeError(kAXErrorAttributeUnsupported)];
    }
    *out = CFBridgingRetain(result);
    return kAXErrorSuccess;
}

static AXError readSingle(AXUIElementRef item, CFStringRef attribute, CFTypeRef *out) {
    singles++;
    NSDictionary *node = (__bridge NSDictionary *)item;
    NSString *key = (__bridge NSString *)attribute;
    if ([key isEqual:@"AXValue"]) {
        assert(![node[@"AXSubrole"] isEqual:@"AXSecureTextField"]);
        values++;
    }
    if (!node[key]) return kAXErrorAttributeUnsupported;
    *out = CFBridgingRetain(node[key]);
    return kAXErrorSuccess;
}

static AXError setTimeout(AXUIElementRef item, float seconds) {
    assert(seconds > 0 && seconds <= .15f);
    return kAXErrorSuccess;
}

static NSDictionary<NSNumber *, NSArray *> *windowsByPID;

static AXUIElementRef mockApplication(pid_t pid) {
    return (__bridge_retained AXUIElementRef)@{@"AXWindows": windowsByPID[@(pid)] ?: @[]};
}

static NSDictionary *testInfo;
static int writes;
static AXError setValue(AXUIElementRef item, CFStringRef attribute, CFTypeRef value) {
    assert(CFEqual(attribute, kAXValueAttribute));
    ((__bridge NSMutableDictionary *)item)[@"AXValue"] = (__bridge id)value;
    writes++;
    return kAXErrorSuccess;
}

#define AXIsProcessTrusted() true
#define CGWindowListCopyWindowInfo(options, number) ((__bridge_retained CFArrayRef)@[testInfo])
#define AXUIElementIsAttributeSettable(item, attr, out) (*(out) = true, kAXErrorSuccess)
#define AXUIElementSetAttributeValue setValue
#define AXUIElementCreateApplication mockApplication
#define AXUIElementCopyMultipleAttributeValues readBatch
#define AXUIElementCopyAttributeValue readSingle
#define AXUIElementSetMessagingTimeout setTimeout
#import "../controls_darwin.m"

enum ir_monitor_state ir_get_monitor_state(void) { abort(); }
void ir_note_activation(int pid) { abort(); }
int irDarwinControlAllowed(uintptr_t handle) { return handle == 1; }

static NSArray *visit(NSDictionary *root) {
    NSMutableArray *controls = [NSMutableArray array];
    int remaining = 180;
    batches = singles = values = 0;
    enumerate((__bridge AXUIElementRef)root, @[], CGRectMake(0,0,300,300), controls, &remaining,
              CFAbsoluteTimeGetCurrent() + 1.25);
    return controls;
}

static NSDictionary *axWindowNode(NSString *title, CGRect frame, BOOL minimized) {
    return @{
        @"AXTitle": title, @"AXMinimized": @(minimized),
        @"AXPosition": CFBridgingRelease(AXValueCreate(kAXValueTypeCGPoint, &frame.origin)),
        @"AXSize": CFBridgingRelease(AXValueCreate(kAXValueTypeCGSize, &frame.size))
    };
}

static NSDictionary *visibleWindow(int pid, unsigned number, CGRect frame) {
    // WindowServer can omit the title when Screen Recording is denied.
    return @{
        (__bridge NSString *)kCGWindowOwnerPID: @(pid),
        (__bridge NSString *)kCGWindowNumber: @(number),
        (__bridge NSString *)kCGWindowLayer: @0, (__bridge NSString *)kCGWindowAlpha: @1,
        (__bridge NSString *)kCGWindowBounds: CFBridgingRelease(CGRectCreateDictionaryRepresentation(frame))
    };
}

static void testWindowMatching(void) {
    pid_t pid = getpid() + 1;
    CGRect left = CGRectMake(-720, 40, 500, 350), right = CGRectMake(100, 250, 530, 400);
    NSDictionary *first = visibleWindow(pid, 17, left);
    NSDictionary *second = visibleWindow(pid, 18, right);
    NSArray *visible = @[first, second];
    NSDictionary *notes = axWindowNode(@"Notes", left, NO);
    NSDictionary *other = axWindowNode(@"Notes 2", right, NO);
    windowsByPID = @{@(pid): @[other, notes]};
    struct ir_capture_result match = findAccessibleWindow(@"NOTES", visible);
    assert(match.status == IR_CAPTURE_OK && match.window_id == 17 && match.window_pid == pid);
    assert(match.window_x == -720 && match.window_y == 40 && match.window_width == 500 && match.window_height == 350);
    assert(!strcmp(match.title, "Notes") && !match.size && !match.data);
    free(match.title);
    match = findAccessibleWindow(@"tes 2", visible);
    assert(match.status == IR_CAPTURE_OK && match.window_id == 18);
    free(match.title);
    assert(findAccessibleWindow(@"Not", visible).status == IR_CAPTURE_AMBIGUOUS);
    match = findAccessibleWindow(@"Notes", @[second]);
    assert(match.status == IR_CAPTURE_OK && match.window_id == 18);
    free(match.title);
    assert(findAccessibleWindow(@"Notes", @[visibleWindow(pid + 1, 17, left)]).status == IR_CAPTURE_NOT_FOUND);
    assert(findAccessibleWindow(@"Notes", @[visibleWindow(pid, 17, CGRectOffset(left, 10, 0))]).status == IR_CAPTURE_NOT_FOUND);
    windowsByPID = @{@(pid): @[notes, axWindowNode(@"Notes", right, NO)]};
    assert(findAccessibleWindow(@"Notes", visible).status == IR_CAPTURE_AMBIGUOUS);
    windowsByPID = @{@(pid): @[axWindowNode(@"Notes", left, YES)]};
    assert(findAccessibleWindow(@"Notes", visible).status == IR_CAPTURE_NOT_FOUND);
    windowsByPID = @{@(pid): @[notes]};
    NSMutableDictionary *excluded = [first mutableCopy];
    excluded[(__bridge NSString *)kCGWindowLayer] = @1;
    assert(findAccessibleWindow(@"Notes", @[excluded]).status == IR_CAPTURE_NOT_FOUND);
    excluded[(__bridge NSString *)kCGWindowLayer] = @0;
    excluded[(__bridge NSString *)kCGWindowAlpha] = @0;
    assert(findAccessibleWindow(@"Notes", @[excluded]).status == IR_CAPTURE_NOT_FOUND);
}

int main(void) {
    @autoreleasepool {
        testWindowMatching();
        CGPoint origin = CGPointMake(1.5, 2);
        CGSize size = CGSizeMake(15, 10);
        NSMutableDictionary *field = [@{
            @"AXRole": @"AXTextField", @"AXValue": @"normal",
            @"AXPosition": CFBridgingRelease(AXValueCreate(kAXValueTypeCGPoint, &origin)),
            @"AXSize": CFBridgingRelease(AXValueCreate(kAXValueTypeCGSize, &size)),
            @"AXPlaceholderValue": @"Search", @"AXTitle": NSNull.null
        } mutableCopy];
        NSMutableDictionary *secure = [field mutableCopy];
        secure[@"AXSubrole"] = @"AXSecureTextField";
        secure[@"AXEnabled"] = @NO;
        NSMutableDictionary *root = [@{@"AXRole": @"AXWindow", @"AXChildren": @[field, secure]} mutableCopy];
        NSArray *normal = visit(root);
        assert(normal.count == 2 && batches == 3 && singles == 1 && values == 1);
        assert([normal[0][@"value"] isEqual:@"normal"] && [normal[1][@"value"] isEqual:@""]);
        assert([normal[0][@"enabled"] boolValue] && ![normal[1][@"enabled"] boolValue]);
        assert([normal[0][@"identity"][@"name"] isEqual:@"Search"]);
        assert([normal[0][@"identity"][@"bounds"][@"w"] intValue] == 16);

        NSData *json = [NSJSONSerialization dataWithJSONObject:normal[0] options:0 error:NULL];
        NSString *ref = [[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding];
        assert(resolveControl(root, ref.UTF8String, YES) == field);
        field[@"AXValue"] = @"new local draft";
        assert(!resolveControl(root, ref.UTF8String, YES));
        assert(resolveControl(root, ref.UTF8String, NO) == field);
        field[@"AXValue"] = @"normal";
        field[@"AXTitle"] = @"changed";
        assert(!resolveControl(root, ref.UTF8String, NO));
        field[@"AXTitle"] = NSNull.null;

        // Neither a successful direct write nor a last-moment pause may
        // enter the physical monitor or activate a window (both abort above).
        pid_t pid = getpid() + 1;
        CGRect rect = CGRectMake(0, 0, 300, 300);
        NSMutableDictionary *info = [visibleWindow(pid, 17, rect) mutableCopy];
        info[(__bridge NSString *)kCGWindowIsOnscreen] = @YES;
        testInfo = info;
        NSMutableDictionary *window = [axWindowNode(@"Test", rect, NO) mutableCopy];
        window[@"AXChildren"] = root[@"AXChildren"];
        windowsByPID = @{@(pid): @[window]};
        struct ir_target_window target = {17, pid, 0, 0, 300, 300};
        assert(ir_ax_apply(target, "Test", ref.UTF8String, IR_AX_SET_TEXT, "blocked", 1, 2) == IR_ACTION_BUSY);
        assert(writes == 0);
        assert(ir_ax_apply(target, "Test", ref.UTF8String, IR_AX_SET_TEXT, "saved", 1, 1) == IR_ACTION_OK);
        assert(writes == 1 && [field[@"AXValue"] isEqual:@"saved"]);
        assert(ir_ax_apply(target, "Test", ref.UTF8String, IR_AX_SET_TEXT, "stale", 1, 1) == IR_ACTION_STALE);
        assert(writes == 1);
        field[@"AXValue"] = @"normal";

        batchStatus = kAXErrorNotImplemented;
        assert([visit(root) isEqual:normal] && values == 1);
        batchStatus = kAXErrorCannotComplete;
        assert(visit(root).count == 0 && singles == 0);
        batchStatus = kAXErrorSuccess;
        secure[@"AXSubrole"] = attributeError(kAXErrorCannotComplete);
        assert(visit(root).count == 1 && values == 1);

        NSMutableArray *children = [NSMutableArray array];
        for (int i = 0; i < 300; i++) [children addObject:field];
        root[@"AXChildren"] = children;
        assert(visit(root).count == 80 && batches == 81 && singles == 80);
        field[@"AXRole"] = @"AXButton";
        assert(visit(root).count == 80 && batches == 81 && singles == 0);
        field[@"AXRole"] = @"AXGroup";
        assert(visit(root).count == 0 && batches == 180 && singles == 0);
    }
}
