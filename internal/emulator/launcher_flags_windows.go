//go:build windows

package emulator

// openNoFollow is a no-op on Windows, which has no O_NOFOLLOW equivalent.
const openNoFollow = 0
