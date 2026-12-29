#import <AppKit/AppKit.h>

// ICNS uses big-endian block lengths, including each eight-byte header.
// Write modern PNG representations directly from the vector artwork.
static void header(NSMutableData *data, const char *type, NSUInteger length) {
    uint32_t size = CFSwapInt32HostToBig((uint32_t)length + 8);
    [data appendBytes:type length:4];
    [data appendBytes:&size length:4];
}

int main(int argc, char **argv) {
    @autoreleasepool {
        if (argc != 3) return 1;
        NSImage *icon = [[NSImage alloc] initWithContentsOfFile:@(argv[1])];
        if (!icon) return 1;
        const struct { const char *type; int width; } sizes[] = {
            {"icp4", 16}, {"icp5", 32}, {"ic07", 128}, {"ic08", 256}, {"ic09", 512},
            {"ic11", 32}, {"ic12", 64}, {"ic13", 256}, {"ic14", 512}, {"ic10", 1024}
        };
        NSMutableData *blocks = [NSMutableData data];
        for (size_t i = 0; i < sizeof(sizes) / sizeof(sizes[0]); i++) {
            int width = sizes[i].width;
            NSBitmapImageRep *rep = [[NSBitmapImageRep alloc]
                initWithBitmapDataPlanes:NULL pixelsWide:width pixelsHigh:width bitsPerSample:8
                samplesPerPixel:4 hasAlpha:YES isPlanar:NO colorSpaceName:NSCalibratedRGBColorSpace
                bytesPerRow:0 bitsPerPixel:0];
            [NSGraphicsContext saveGraphicsState];
            NSGraphicsContext.currentContext = [NSGraphicsContext graphicsContextWithBitmapImageRep:rep];
            [icon drawInRect:NSMakeRect(0, 0, width, width)];
            [NSGraphicsContext restoreGraphicsState];
            NSData *png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
            if (!png.length) return 1;
            header(blocks, sizes[i].type, png.length);
            [blocks appendData:png];
        }
        NSMutableData *data = [NSMutableData data];
        header(data, "icns", blocks.length);
        [data appendData:blocks];
        return [data writeToFile:@(argv[2]) atomically:YES] ? 0 : 1;
    }
}
