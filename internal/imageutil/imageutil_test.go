package imageutil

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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createTestImage returns a width×height gradient JPEG.
func createTestImage(width, height int) []byte {
	return encodeImage(width, height, func(w io.Writer) error {
		return jpeg.Encode(w, gradientImage(width, height), &jpeg.Options{Quality: 90})
	})
}

// createTestPNGImage returns a width×height gradient PNG.
func createTestPNGImage(width, height int) []byte {
	return encodeImage(width, height, func(w io.Writer) error {
		return png.Encode(w, gradientImage(width, height))
	})
}

// createTestGIFImage returns a width×height single-frame GIF.
func createTestGIFImage(width, height int) []byte {
	return encodeImage(width, height, func(w io.Writer) error {
		return gif.Encode(w, gradientImage(width, height), nil)
	})
}

func gradientImage(width, height int) image.Image {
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

func encodeImage(width, height int, enc func(w io.Writer) error) []byte {
	var buf bytes.Buffer
	if err := enc(&buf); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestResizeImage(t *testing.T) {
	tests := []struct {
		name         string
		input        []byte
		maxW, maxH   int
		wantMIME     string
		wantFormat   string // registered image format of the output; "" skips the check
		wantW, wantH int    // 0 means dimensions are not checked
		wantPassthru bool   // output must equal the input bytes
	}{
		{
			name:  "small image re-encoded within limits",
			input: createTestImage(50, 50),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 50, wantH: 50,
		},
		{
			name:  "landscape scaled to fit width",
			input: createTestImage(2000, 1000),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 1280, wantH: 640,
		},
		{
			name:  "portrait scaled to fit height",
			input: createTestImage(1000, 2000),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 360, wantH: 720,
		},
		{
			name:  "square scaled to fit both limits",
			input: createTestImage(2000, 2000),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 720, wantH: 720,
		},
		{
			name:  "image at constraints keeps dimensions",
			input: createTestImage(1280, 720),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 1280, wantH: 720,
		},
		{
			name:  "slightly larger image scaled down",
			input: createTestImage(1300, 750),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 1248, wantH: 720,
		},
		{
			name:  "custom constraints honored",
			input: createTestImage(2000, 1000),
			maxW:  640, maxH: 480,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 640, wantH: 320,
		},
		{
			// 20MP: above the old 16.7MP budget, within the 64MP budget —
			// high-resolution phone photos must be downscaled, not rejected.
			name:  "high-res photo within budget is downscaled",
			input: createTestImage(5000, 4000),
			maxW:  1280, maxH: 720,
			wantMIME: "image/jpeg", wantFormat: "jpeg", wantW: 900, wantH: 720,
		},
		{
			name:  "PNG keeps PNG format and transparency",
			input: createTestPNGImage(2000, 1000),
			maxW:  1280, maxH: 720,
			wantMIME: "image/png", wantFormat: "png", wantW: 1280, wantH: 640,
		},
		{
			name:  "GIF passes through unchanged",
			input: createTestGIFImage(100, 100),
			maxW:  1280, maxH: 720,
			wantMIME: "", wantPassthru: true,
		},
		{
			name:  "undecodable data passes through unchanged",
			input: []byte("this is not a valid image"),
			maxW:  1280, maxH: 720,
			wantMIME: "", wantPassthru: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, mime, err := ResizeImage(tt.input, tt.maxW, tt.maxH)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMIME, mime, "returned MIME type")

			if tt.wantPassthru {
				assert.Equal(t, tt.input, out, "passthrough output must equal input")
				return
			}

			img, format, err := image.Decode(bytes.NewReader(out))
			require.NoError(t, err, "output must be decodable")
			if tt.wantFormat != "" {
				assert.Equal(t, tt.wantFormat, format, "output format")
			}
			if tt.wantW > 0 {
				bounds := img.Bounds()
				assert.LessOrEqual(t, bounds.Dx(), tt.maxW, "width within constraint")
				assert.LessOrEqual(t, bounds.Dy(), tt.maxH, "height within constraint")
				assert.Equal(t, tt.wantW, bounds.Dx(), "exact width")
				assert.Equal(t, tt.wantH, bounds.Dy(), "exact height")
			}
		})
	}
}

func TestResizeImageReducesBytes(t *testing.T) {
	large := createTestImage(2000, 1000)
	out, _, err := ResizeImage(large, MaxImageWidth, MaxImageHeight)
	require.NoError(t, err)
	assert.Less(t, len(out), len(large), "downscaled image must be smaller than the original")
}

// headerOnlyPNG returns a PNG carrying only a valid IHDR header (the given
// dimensions) and IEND — no pixel data. image.DecodeConfig can parse it,
// which lets tests exercise the pixel-budget guard without allocating a
// huge image.
func headerOnlyPNG(width, height int) []byte {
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

func TestResizeImageRejectsPixelBomb(t *testing.T) {
	// A 10000×10000 image (100MP) would be a ~400MB RGBA buffer if decoded;
	// the pixel-budget guard must reject it from the header before any pixel
	// data is materialized, with a sentinel error callers can match.
	bomb := headerOnlyPNG(10000, 10000)
	out, mime, err := ResizeImage(bomb, MaxImageWidth, MaxImageHeight)
	require.ErrorIs(t, err, ErrPixelBudgetExceeded)
	assert.Nil(t, out)
	assert.Empty(t, mime)
}

func TestResizeImagePreservesPNGTransparency(t *testing.T) {
	// A semi-transparent PNG must stay PNG (and keep its alpha) after
	// downscaling — re-encoding it as JPEG would destroy the transparency.
	src := image.NewRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			src.Set(x, y, color.RGBA{R: 255, A: 128})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, src))

	out, mime, err := ResizeImage(buf.Bytes(), 50, 50)
	require.NoError(t, err)
	assert.Equal(t, "image/png", mime)

	img, format, err := image.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	assert.Equal(t, "png", format)

	// Interior pixels of a uniform-alpha image keep their alpha through
	// Catmull-Rom scaling (weights sum to 1, up to encoder rounding).
	// A JPEG re-encode would have made this fully opaque (65535).
	center := img.At(25, 25)
	_, _, _, a := center.RGBA()
	assert.InDelta(t, 128*257, float64(a), 512, "alpha preserved through resize")
}
