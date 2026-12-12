//go:build !windows

package main

import (
	"os"
	"regexp"
	"syscall"
)

var validOdysseusPathRegex = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)

func isSafeOdysseusPathChars(p string) bool {
	return validOdysseusPathRegex.MatchString(p)
}

func isTrustedOdysseusDirOwner(info os.FileInfo) (bool, string) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, "impossibile verificare il proprietario della directory"
	}
	if st.Uid != uint32(os.Getuid()) {
		return false, "la directory deve appartenere all'utente del pannello"
	}
	if info.Mode().Perm()&0022 != 0 {
		return false, "la directory non deve essere scrivibile da gruppo o altri utenti"
	}
	return true, ""
}
