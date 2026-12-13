//go:build linux

package helper

import (
	"os"
	"syscall"
)

// fileOwnerIDs returns the numeric owner UID and GID of fi on Linux.
func fileOwnerIDs(fi os.FileInfo) (uid, gid int, ok bool) {
	if fi == nil {
		return -1, -1, false
	}
	st, okSt := fi.Sys().(*syscall.Stat_t)
	if !okSt || st == nil {
		return -1, -1, false
	}
	return int(st.Uid), int(st.Gid), true
}

// fileOwnerUID returns the numeric owner UID of fi on Linux.
func fileOwnerUID(fi os.FileInfo) (int, bool) {
	uid, _, ok := fileOwnerIDs(fi)
	return uid, ok
}
