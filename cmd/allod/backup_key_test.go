package main

import "testing"

func TestIsValidBackupKey(t *testing.T) {
	valid := []string{
		"0123456789abcdef0123456789abcdef",
		"0123456789ABCDEF0123456789ABCDEF0123456789abcdef",
	}
	for _, k := range valid {
		if !isValidBackupKey(k) {
			t.Errorf("isValidBackupKey(%q) = false, expected true", k)
		}
	}

	invalid := []string{
		"",
		"0123456789abcdef",
		"0123456789abcdef0123456789abcdeg",
		"0123456789abcdef 0123456789abcdef",
		"0123456789abcdef-0123456789abcdef",
	}
	for _, k := range invalid {
		if isValidBackupKey(k) {
			t.Errorf("isValidBackupKey(%q) = true, expected false", k)
		}
	}
}
