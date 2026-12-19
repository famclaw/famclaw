//go:build windows

package emulator

// checkDirOwner is a no-op on Windows, which has no portable uid model for
// os.Stat results; ownership is enforced by the per-user cache location.
func checkDirOwner(string) error { return nil }
