//go:build !windows

package helper

// Test di regressione per il prompt 05 (snapshots.prune cancella directory arbitrarie da root).
// Copiare in internal/helper/ — deve FALLIRE prima del fix e PASSARE dopo.

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makeVictimTree(t *testing.T) string {
	t.Helper()
	victim := filepath.Join(t.TempDir(), "victim")
	for i, d := range []string{"important-a", "important-b", "important-c"} {
		p := filepath.Join(victim, d)
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(p, "data"), []byte("x"), 0600)
		ts := time.Now().Add(-time.Duration(10-i) * time.Hour)
		_ = os.Chtimes(p, ts, ts)
	}
	return victim
}

func countDirs(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// storage_root fuori dalle radici consentite: deve essere rifiutato.
func TestRegression05_SnapshotPruneRejectsForeignStorageRoot(t *testing.T) {
	victim := makeVictimTree(t)
	attackerRoot := t.TempDir()
	if err := os.Symlink(victim, filepath.Join(attackerRoot, ".snapshots")); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	res := s.processRequest(Request{Action: "snapshots.prune", Args: map[string]interface{}{
		"storage_root": attackerRoot, "keep": float64(1),
	}})
	if res.Ok {
		t.Errorf("snapshots.prune ha accettato uno storage_root non consentito: output=%q", res.Output)
	}
	if n := countDirs(t, victim); n != 3 {
		t.Fatalf("cancellate %d directory esterne tramite storage_root arbitrario", 3-n)
	}
}

// storage_root consentito ma ".snapshots" è un symlink: non deve cancellare nulla.
func TestRegression05_SnapshotPruneRefusesSymlinkedSnapshotDir(t *testing.T) {
	victim := makeVictimTree(t)
	storageRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALLOD_STORAGE_DIR", storageRoot)
	if err := os.Symlink(victim, filepath.Join(storageRoot, ".snapshots")); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	_ = s.processRequest(Request{Action: "snapshots.prune", Args: map[string]interface{}{
		"storage_root": storageRoot, "keep": float64(1),
	}})
	if n := countDirs(t, victim); n != 3 {
		t.Fatalf("cancellate %d directory esterne tramite .snapshots symlink", 3-n)
	}
}
