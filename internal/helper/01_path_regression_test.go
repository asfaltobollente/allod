package helper

// Test di regressione per il prompt 01 (injection in smb.conf).
// Copiare in internal/helper/ — deve FALLIRE prima del fix e PASSARE dopo.

import "testing"

func TestRegression01_IsAllowedPathRejectsUnsafeInput(t *testing.T) {
	bad := []string{
		"",
		"relative/path",
		"/mnt/allod-storage/a\n[pwn]\n   path = /\n   root preexec = /bin/touch /tmp/pwned",
		"/mnt/allod-storage/a\rb",
		"/mnt/allod-storage/a\tb",
		"/mnt/allod-storage/a b",
		"/mnt/allod-storage/%U",
		"/mnt/allod-storage/a;b",
		"/mnt/allod-storage/../etc",
		"/etc",
	}
	for _, p := range bad {
		if isAllowedPath(p) {
			t.Errorf("isAllowedPath(%q) = true, atteso false", p)
		}
	}
	good := []string{
		"/mnt/allod-storage",
		"/mnt/allod-storage/shares",
		"/mnt/allod-storage/shares/mario-rossi_1/photos",
		"/mnt/allod-storage/photos/upload/library/0b5c1d2e-aaaa-bbbb-cccc-1234567890ab",
	}
	for _, p := range good {
		if !isAllowedPath(p) {
			t.Errorf("isAllowedPath(%q) = false, atteso true", p)
		}
	}
}

func TestRegression01_SharesApplyRejectsNewlineInPath(t *testing.T) {
	payload := "/mnt/allod-storage/a\n[pwn]\n   path = /\n   root preexec = /bin/touch /tmp/pwned"
	s := &Server{}
	res := s.processRequest(Request{
		Action: "shares.apply",
		Plan:   true, // nessuna modifica al sistema: la validazione deve scattare prima
		Args:   map[string]interface{}{"name": "evil", "path": payload},
	})
	if res.Ok {
		t.Fatalf("shares.apply ha accettato un path con newline (plan=%v)", res.Plan)
	}
}
