// Package imagetest provides shared fixtures for image-handling tests
// across gateways.
package imagetest

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
)

// GradientImage returns a width×height gradient RGBA image (red varies along
// x, green along y, blue along x+y) used as the source for encoded fixtures.
func GradientImage(width, height int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r := uint8((x * 255) / width)
			g := uint8((y * 255) / height)
			b := uint8(((x + y) * 255) / (width + height))
			img.Set(x, y, color.RGBA{r, g, b, 255})
		}
	}
	return img
}

// GradientJPEG returns a width×height gradient JPEG — small in bytes, large
// in pixel dimensions — for resize tests.
func GradientJPEG(width, height int) []byte {
	return encode(func(w io.Writer) error {
		return jpeg.Encode(w, GradientImage(width, height), &jpeg.Options{Quality: 90})
	})
}

// GradientPNG returns a width×height gradient PNG.
func GradientPNG(width, height int) []byte {
	return encode(func(w io.Writer) error {
		return png.Encode(w, GradientImage(width, height))
	})
}

// GIF returns a single-frame width×height GIF. GIF cannot be re-encoded by
// imageutil, so it passes through the resize path unchanged.
func GIF(width, height int) []byte {
	return encode(func(w io.Writer) error {
		return gif.Encode(w, GradientImage(width, height), nil)
	})
}

func encode(enc func(w io.Writer) error) []byte {
	var buf bytes.Buffer
	if err := enc(&buf); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// HeaderOnlyPNG returns a PNG carrying only a valid IHDR header (the given
// dimensions) plus IEND, with no pixel data. Pixel-budget guards can then
// be tested without allocating a huge decoded image: image.DecodeConfig
// reads the declared dimensions from the header alone.
func HeaderOnlyPNG(width, height int) []byte {
	chunk := func(typ string, data []byte) []byte {
		out := make([]byte, 12+len(data))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(data)))
		copy(out[4:8], typ)
		copy(out[8:8+len(data)], data)
		binary.BigEndian.PutUint32(out[8+len(data):], crc32.ChecksumIEEE(append([]byte(typ), data...)))
		return out
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // color type: RGB
	out := append([]byte("\x89PNG\r\n\x1a\n"), chunk("IHDR", ihdr)...)
	return append(out, chunk("IEND", nil)...)
}
