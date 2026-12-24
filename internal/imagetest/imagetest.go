// Package imagetest provides shared fixtures for image-handling tests
// across gateways.
package imagetest

import (
	"encoding/binary"
	"hash/crc32"
)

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
