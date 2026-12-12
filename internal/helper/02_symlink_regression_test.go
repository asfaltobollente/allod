//go:build !windows

package helper

// Test di regressione per il prompt 02 (chown/chmod che seguono symlink).
// Copiare in internal/helper/ — deve FALLIRE prima del fix e PASSARE dopo.
// Funziona anche senza root (verifica i permessi, che il proprietario può cambiare).

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegression02_PrepareModuleStorageDoesNotFollowSymlinks(t *testing.T) {
	storageRoot := t.TempDir()

	// "Vittima": una directory e un file FUORI dallo storage (sta per /etc e /etc/shadow).
	victimDir := filepath.Join(t.TempDir(), "victim")
	if err := os.Mkdir(victimDir, 0755); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(victimDir, "shadow-like")
	if err := os.WriteFile(victimFile, []byte("root:secret\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// L'utente del pannello sostituisce "secrets" con un symlink e pianta un symlink come file .env.
	if err := os.MkdirAll(filepath.Join(storageRoot, "passwords"), 0775); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(storageRoot, "passwords", "secrets")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimFile, filepath.Join(victimDir, "vaultwarden.env")); err != nil {
		t.Fatal(err)
	}

	_ = PrepareModuleStorage(storageRoot, "passwords", false) // può (e dovrebbe) restituire errore

	di, err := os.Stat(victimDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := di.Mode().Perm(); got != 0755 || di.Mode()&os.ModeSetgid != 0 {
		t.Errorf("directory esterna modificata tramite symlink: mode=%v (atteso drwxr-xr-x)", di.Mode())
	}
	fi, err := os.Stat(victimFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("file esterno modificato tramite symlink: mode=%v (atteso -rw-------)", fi.Mode())
	}
	data, _ := os.ReadFile(victimFile)
	if string(data) != "root:secret\n" {
		t.Errorf("contenuto del file esterno alterato: %q", data)
	}
}
