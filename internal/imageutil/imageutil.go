// Package imageutil provides shared image processing utilities.
package imageutil

import (
	"bytes"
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

// ResizeImage scales an image down to fit within maxWidth×maxHeight while
// preserving aspect ratio, re-encoding it in the same format: JPEG at quality
// 85, PNG with transparency preserved. Formats that cannot be re-encoded
// (GIF, WebP) and undecodable data pass through unchanged.
//
// It returns the output bytes and their MIME type. When the input passes
// through unchanged, the MIME type is "" so callers can keep their own.
func ResizeImage(imageData []byte, maxWidth, maxHeight int) ([]byte, string, error) {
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
