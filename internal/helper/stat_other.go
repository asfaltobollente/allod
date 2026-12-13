//go:build !linux

package helper

import "os"

// fileOwnerIDs is unavailable on non-Linux hosts.
func fileOwnerIDs(os.FileInfo) (int, int, bool) {
	return -1, -1, false
}

// fileOwnerUID is unavailable on non-Linux hosts.
func fileOwnerUID(os.FileInfo) (int, bool) {
	return -1, false
}
