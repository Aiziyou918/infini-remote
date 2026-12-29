package gui

import (
	"bytes"
	"image"
	"image/jpeg"
	"math/rand/v2"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func noisyFrame(width, height int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(img.Pix); i += 4 {
		n := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(n), byte(n>>8), byte(n>>16), 255
	}
	return img
}

func TestScreenshotInlineBudget(t *testing.T) {
	frame := noisyFrame(1500, 900)
	for _, format := range []string{"jpeg", "png"} {
		var snap CapturedSnapshot
		if err := encodeScreenshot(&snap, frame, protocol.GUIObserveParams{InlineImage: true, Format: format, MaxWidth: 1400}); err != nil {
			t.Fatal(err)
		}
		if len(snap.ImageBytes) > protocol.MaxInlineImageBytes || snap.ImageWidth > 1024 {
			t.Fatalf("oversized %s: %d bytes at width %d", format, len(snap.ImageBytes), snap.ImageWidth)
		}
		img, kind, err := image.Decode(bytes.NewReader(snap.ImageBytes))
		if err != nil || kind != format || snap.ImageMime != "image/"+kind || img.Bounds().Dx() != snap.ImageWidth || img.Bounds().Dy() != snap.ImageHeight {
			t.Fatalf("inconsistent %s metadata, got %s, %v", format, kind, err)
		}
		t.Logf("%s %dx%d, %d bytes", kind, snap.ImageWidth, snap.ImageHeight, len(snap.ImageBytes))
	}
}

func TestScreenshotJPEGQuality(t *testing.T) {
	frame := noisyFrame(170, 110)
	for _, tc := range []struct {
		inline          bool
		requested, want int
	}{{false, 0, 82}, {true, 0, 75}, {true, 33, 33}, {false, 93, 93}} {
		var s CapturedSnapshot
		if err := encodeScreenshot(&s, frame, protocol.GUIObserveParams{InlineImage: tc.inline, Format: "jpeg", Quality: tc.requested}); err != nil {
			t.Fatal(err)
		}
		var expected bytes.Buffer
		if err := jpeg.Encode(&expected, frame, &jpeg.Options{Quality: tc.want}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expected.Bytes(), s.ImageBytes) || s.jpegQuality != tc.want {
			t.Fatalf("wrong quality for %+v", tc)
		}
	}
}
