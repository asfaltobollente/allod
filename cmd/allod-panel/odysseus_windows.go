//go:build windows

package main

import (
	"os"
	"strings"
)

func isSafeOdysseusPathChars(p string) bool {
	return !strings.ContainsAny(p, "\r\n\x00;$|`&<>\"'")
}

func isTrustedOdysseusDirOwner(_ os.FileInfo) (bool, string) {
	return true, ""
}
