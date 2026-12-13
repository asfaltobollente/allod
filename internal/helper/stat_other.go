//go:build !linux

package helper

import "os"

// fileOwnerUID is unavailable on non-Linux hosts.
func fileOwnerUID(os.FileInfo) (int, bool) {
	return -1, false
}
