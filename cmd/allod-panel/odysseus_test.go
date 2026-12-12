package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExtractOdysseusTempPassword(t *testing.T) {
	tests := []struct {
		name string
		logs string
		want string
	}{
		{"empty", "", ""},
		{"no password", "INFO: starting uvicorn\nINFO: ready", ""},
		{"temporary password", "INFO: Created admin account\nTemporary password: Xy7-abc_123\nINFO: ready", "Xy7-abc_123"},
		{"case and equals", "TEMPORARY PASSWORD = s3cret!", "s3cret!"},
		{"boxed output", "║ Temporary password: Abc123XYZ ║", "Abc123XYZ"},
		{"ansi codes", "\x1b[33mTemporary password: Zz99\x1b[0m", "Zz99"},
		{"quoted", `Temporary password: "quoted123"`, "quoted123"},
		{"latest wins", "Temporary password: old111\nrestart\nTemporary password: new222", "new222"},
		{"generic fallback", "admin password: fallback42", "fallback42"},
		{"temporary preferred over generic", "db password: dbpass\nTemporary password: adminpass", "adminpass"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractOdysseusTempPassword(tt.logs); got != tt.want {
				t.Errorf("extractOdysseusTempPassword() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectOdysseusMode(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Empty dir -> unknown
	if m := detectOdysseusMode(tempDir); m != "unknown" {
		t.Errorf("expected 'unknown', got %s", m)
	}

	// 2. Git dir
	gitDir := t.TempDir()
	_ = os.Mkdir(filepath.Join(gitDir, ".git"), 0755)
	if m := detectOdysseusMode(gitDir); m != "git" {
		t.Errorf("expected 'git', got %s", m)
	}

	// 3. Docker compose dir
	dockerDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dockerDir, "docker-compose.yml"), []byte("version: '3'"), 0644)
	if m := detectOdysseusMode(dockerDir); m != "docker" {
		t.Errorf("expected 'docker', got %s", m)
	}
}

func TestIsTrustedOdysseusPath(t *testing.T) {
	validDir := filepath.Join(t.TempDir(), "odysseus-src")
	if err := os.MkdirAll(validDir, 0755); err != nil {
		t.Fatal(err)
	}

	if ok, reason := isTrustedOdysseusPath(""); ok {
		t.Fatalf("empty path should be rejected, got ok (%s)", reason)
	}
	if ok, _ := isTrustedOdysseusPath("relative/odysseus"); ok {
		t.Fatalf("relative path should be rejected")
	}
	if ok, _ := isTrustedOdysseusPath(validDir + "/../odysseus-src"); ok {
		t.Fatalf("unclean path with '..' should be rejected")
	}
	if ok, _ := isTrustedOdysseusPath(filepath.Join(validDir, "missing")); ok {
		t.Fatalf("missing directory should be rejected")
	}
	filePath := filepath.Join(validDir, "notadir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := isTrustedOdysseusPath(filePath); ok {
		t.Fatalf("regular file path should be rejected")
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(validDir, 0755); err != nil {
			t.Fatal(err)
		}
		if ok, reason := isTrustedOdysseusPath(validDir); !ok {
			t.Fatalf("owned 0755 dir %q should be trusted, got: %s", validDir, reason)
		}

		// World/group writable directory must be rejected.
		if err := os.Chmod(validDir, 0775); err != nil {
			t.Fatal(err)
		}
		if ok, _ := isTrustedOdysseusPath(validDir); ok {
			t.Fatalf("0775 directory should be rejected")
		}
		_ = os.Chmod(validDir, 0755)

		if ok, _ := isTrustedOdysseusPath(validDir + ";id"); ok {
			t.Fatalf("path with shell metacharacters should be rejected")
		}
		if ok, _ := isTrustedOdysseusPath("/mnt/allod-storage/shares/evil"); ok {
			t.Fatalf("path under /mnt/allod-storage/shares should be rejected")
		}
	} else {
		if ok, reason := isTrustedOdysseusPath(validDir); !ok {
			t.Fatalf("owned dir %q should be trusted on Windows, got: %s", validDir, reason)
		}
		if ok, _ := isTrustedOdysseusPath(filepath.Join(validDir, "a;b")); ok {
			t.Fatalf("path with semicolon should be rejected")
		}
	}

	det := detectOdysseus("relative/../untrusted")
	if det.Path == "relative/../untrusted" {
		t.Fatalf("detectOdysseus must ignore untrusted customPath")
	}
}

func TestHandleOdysseusUpdateRejectsUntrustedPath(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/modules/odysseus/update", strings.NewReader(`{"path":"relative/evil"}`))
	w := httptest.NewRecorder()
	handleOdysseusUpdate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for untrusted path, got %d (body: %s)", w.Code, w.Body.String())
	}
	var resp PanelResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Status != "error" {
		t.Fatalf("expected error JSON response, got: %s", w.Body.String())
	}
}
