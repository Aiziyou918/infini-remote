package gui

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"strings"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Zero selects lossless PNG in both ImageIO and the Go encoder.
func screenshotJPEGQuality(p protocol.GUIObserveParams) int {
	if !strings.EqualFold(p.Format, "jpeg") && !strings.EqualFold(p.Format, "jpg") {
		return 0
	}
	if p.Quality != 0 {
		return p.Quality
	}
	if p.InlineImage {
		return 75
	}
	return 82
}

// Encode a single captured frame before deriving control bounds, snapshot
// coordinates, the image hash and the token. Never recapture a changing UI to
// satisfy a byte budget. Explicit PNG requests remain lossless at the final size.
func encodeScreenshot(s *CapturedSnapshot, source image.Image, p protocol.GUIObserveParams) error {
	quality := screenshotJPEGQuality(p)
	asJPEG := quality != 0
	s.ImageMime = "image/png"
	if asJPEG {
		s.ImageMime = "image/jpeg"
	}
	width := p.MaxWidth
	if width <= 0 {
		width = 1280
	}
	width = min(width, source.Bounds().Dx())
	var buf bytes.Buffer
	for {
		img := source
		if width < source.Bounds().Dx() {
			if s.macGeneration != 0 && s.ScreenBounds.W > 0 {
				// Match ScreenCaptureKit rounding when verifying a later click.
				height := (width*s.ScreenBounds.H + s.ScreenBounds.W/2) / s.ScreenBounds.W
				img = resizeFrame(source, width, max(1, height))
			} else {
				img = downscaleImage(source, width)
			}
		}
		var err error
		buf.Reset()
		if asJPEG {
			err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
		} else {
			err = png.Encode(&buf, img)
		}
		if err != nil {
			return err
		}
		if !p.InlineImage || buf.Len() <= protocol.MaxInlineImageBytes {
			s.jpegQuality = quality
			s.ImageBytes = buf.Bytes()
			if p.InlineImage && buf.Cap() > 2*protocol.MaxInlineImageBytes {
				s.ImageBytes = bytes.Clone(s.ImageBytes)
			}
			s.ImageWidth, s.ImageHeight = img.Bounds().Dx(), img.Bounds().Dy()
			return nil
		}
		if asJPEG && quality > 50 {
			quality = max(50, quality-25)
			continue
		}
		// Shrink in both dimensions, including very narrow portrait windows.
		if width <= 1 {
			source = resizeFrame(source, 1, max(1, source.Bounds().Dy()/2))
		} else {
			width = max(1, min(1024, width*3/4))
		}
	}
}

func downscaleImage(src image.Image, width int) *image.RGBA {
	return resizeFrame(src, width, max(1, src.Bounds().Dy()*width/src.Bounds().Dx()))
}

func resizeFrame(src image.Image, w, h int) *image.RGBA {
	bounds := src.Bounds()
	if rgba, ok := src.(*image.RGBA); ok && w >= bounds.Dx() && h >= bounds.Dy() {
		return rgba
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	rgba, fast := src.(*image.RGBA)
	for y := 0; y < h; y++ {
		sy := bounds.Min.Y + y*bounds.Dy()/h
		for x := 0; x < w; x++ {
			sx := bounds.Min.X + x*bounds.Dx()/w
			if fast {
				dst.SetRGBA(x, y, rgba.RGBAAt(sx, sy))
			} else {
				dst.Set(x, y, src.At(sx, sy))
			}
		}
	}
	return dst
}
