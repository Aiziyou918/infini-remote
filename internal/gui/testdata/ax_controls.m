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

#define AXUIElementCopyMultipleAttributeValues readBatch
#define AXUIElementCopyAttributeValue readSingle
#define AXUIElementSetMessagingTimeout setTimeout
#import "../controls_darwin.m"

enum ir_monitor_state ir_get_monitor_state(void) { abort(); }
void ir_note_activation(int pid) { abort(); }

static NSArray *visit(NSDictionary *root) {
    NSMutableArray *controls = [NSMutableArray array];
    int remaining = 180;
    batches = singles = values = 0;
    enumerate((__bridge AXUIElementRef)root, @[], CGRectMake(0,0,300,300), controls, &remaining,
              CFAbsoluteTimeGetCurrent() + 1.25);
    return controls;
}

int main(void) {
    @autoreleasepool {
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
        assert(resolveControl(root, ref.UTF8String) == field);
        field[@"AXTitle"] = @"changed";
        assert(!resolveControl(root, ref.UTF8String));
        field[@"AXTitle"] = NSNull.null;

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
