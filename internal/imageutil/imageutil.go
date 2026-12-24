// Package imageutil provides shared image processing utilities.
package imageutil

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	_ "image/gif"
)

// Limits applied to inbound images by every gateway before an image reaches
// the LLM.
const (
	// MaxImageBytes is the maximum size in bytes an image attachment may have
	// after processing (5MB, RPi-friendly).
	MaxImageBytes = 5 * 1024 * 1024
	// MaxImageWidth is the maximum image width in pixels sent to the LLM
	// (aspect ratio preserved when downscaling).
	MaxImageWidth = 1280
	// MaxImageHeight is the maximum image height in pixels sent to the LLM
	// (aspect ratio preserved when downscaling).
	MaxImageHeight = 720
)

// maxImagePixels bounds the decoded pixel count of an inbound image so a
// small crafted file (e.g. a PNG that decompresses to enormous RGBA
// dimensions) cannot drive a multi-gigabyte allocation during decode.
// 64MP keeps the worst-case decode buffer around 268MB while covering
// 48MP/50MP phone sensors (incl. high-resolution modes) with headroom.
// Sensors above the budget (e.g. 108MP/200MP pro modes) are rejected
// explicitly via ErrPixelBudgetExceeded rather than passed through at
// full resolution.
const maxImagePixels = 64 * 1024 * 1024

// ErrPixelBudgetExceeded reports an inbound image whose decoded dimensions
// exceed the pixel budget. Callers must skip the image instead of falling
// back to the original bytes: decoding it would risk the memory budget and
// forwarding it would exceed the byte cap and the LLM's vision limits.
var ErrPixelBudgetExceeded = errors.New("image exceeds pixel budget")

// ResizeImage scales an image down to fit within maxWidth×maxHeight while
// preserving aspect ratio, re-encoding it in the same format: JPEG at quality
// 85, PNG with transparency preserved. Formats that cannot be re-encoded
// (GIF, WebP) and undecodable data pass through unchanged. Images whose
// decoded dimensions exceed the pixel budget fail with
// ErrPixelBudgetExceeded so callers can skip them explicitly.
//
// It returns the output bytes and their MIME type. When the input passes
// through unchanged, the MIME type is "" so callers can keep their own.
func ResizeImage(imageData []byte, maxWidth, maxHeight int) ([]byte, string, error) {
	// Probe the header first: DecodeConfig parses dimensions without
	// allocating the decoded buffer, so an oversized image is rejected
	// before any pixel data is materialized.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(imageData))
	if err != nil {
		// Undecodable data: pass through unchanged so the caller can decide.
		return imageData, "", nil
	}
	if pixels := uint64(cfg.Width) * uint64(cfg.Height); pixels > maxImagePixels {
		return nil, "", fmt.Errorf("%w: %dx%d = %d pixels exceeds %d pixel budget",
			ErrPixelBudgetExceeded, cfg.Width, cfg.Height, pixels, maxImagePixels)
	}

	img, imgFormat, err := image.Decode(bytes.NewReader(imageData))
	if err != nil {
		// Undecodable data: pass through unchanged so the caller can decide.
		return imageData, "", nil
	}
	if imgFormat != "jpeg" && imgFormat != "png" {
		// Unsupported format (GIF/WebP): pass through unchanged.
		return imageData, "", nil
	}

	bounds := img.Bounds()
	origWidth := bounds.Dx()
	origHeight := bounds.Dy()

	// Compute a uniform scale so both dimensions fit within the constraints.
	newWidth, newHeight := origWidth, origHeight
	if origWidth > maxWidth || origHeight > maxHeight {
		scale := float64(maxWidth) / float64(origWidth)
		if heightScale := float64(maxHeight) / float64(origHeight); heightScale < scale {
			scale = heightScale
		}
		newWidth = int(float64(origWidth) * scale)
		newHeight = int(float64(origHeight) * scale)
	}
	// Ensure we don't go below 1 pixel.
	if newWidth < 1 {
		newWidth = 1
	}
	if newHeight < 1 {
		newHeight = 1
	}

	var resized image.Image = img
	if newWidth != origWidth || newHeight != origHeight {
		scaled := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))
		// Scale using Catmull-Rom resampling.
		draw.CatmullRom.Scale(scaled, scaled.Bounds(), img, img.Bounds(), draw.Over, nil)
		resized = scaled
	}

	// Encode in the same format as the input.
	var buf bytes.Buffer
	mime := "image/jpeg"
	if imgFormat == "png" {
		// For PNG, preserve transparency.
		mime = "image/png"
		err = png.Encode(&buf, resized)
	} else {
		err = jpeg.Encode(&buf, resized, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		return nil, "", fmt.Errorf("encoding image: %w", err)
	}
	return buf.Bytes(), mime, nil
}
