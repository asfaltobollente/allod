//go:build linux

package helper

import (
	"os"
	"syscall"
)

// fileOwnerUID returns the numeric owner UID of fi on Linux.
func fileOwnerUID(fi os.FileInfo) (int, bool) {
	if fi == nil {
		return -1, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return -1, false
	}
	return int(st.Uid), true
}
