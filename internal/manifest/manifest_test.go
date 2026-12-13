package manifest

import (
	"path/filepath"
	"testing"
)

func TestIsValidModule(t *testing.T) {
	validModules := []string{"ai-workspace", "backup", "cloud", "media", "network", "odysseus", "passwords", "photos", "search", "shares", "storage", "watch"}
	for _, mod := range validModules {
		if !IsValidModule(mod) {
			t.Errorf("expected valid module %q to be recognized", mod)
		}
	}

	invalidModules := []string{"../x", "../../etc", "unknown", "", "root", "bin", "../", "/etc/passwd"}
	for _, mod := range invalidModules {
		if IsValidModule(mod) {
			t.Errorf("SECURITY: expected invalid module %q to be rejected", mod)
		}
	}
}

func TestAIWorkspaceManifestAndNoPortConflicts(t *testing.T) {
	seenPorts := map[int]string{8080: "allod-panel"}
	for mod := range KnownModules {
		mPath := filepath.Join("..", "..", "modules", mod, "module.yaml")
		m, err := LoadManifest(mPath)
		if err != nil {
			t.Fatalf("LoadManifest(%s) failed: %v", mPath, err)
		}
		if m.ID != mod {
			t.Errorf("manifest ID mismatch for %s: got %q", mod, m.ID)
		}
		for _, p := range m.Ports {
			if prev, exists := seenPorts[p.N]; exists {
				t.Errorf("port %d conflict between %s and %s", p.N, prev, mod)
			}
			seenPorts[p.N] = mod
		}
	}
}
