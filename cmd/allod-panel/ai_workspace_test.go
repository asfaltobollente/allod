package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateModelDownloadURL(t *testing.T) {
	good := []string{
		"https://huggingface.co/ggml-org/gemma-3-1b-it-GGUF/resolve/main/gemma-3-1b-it-Q4_K_M.gguf",
		"https://huggingface.co/mistralai/Ministral-3-3B-Instruct-2512-GGUF/resolve/main/Ministral-3-3B-Instruct-2512-Q4_K_M.gguf",
	}
	for _, u := range good {
		if _, base, err := validateModelDownloadURL(u); err != nil || !strings.HasSuffix(base, ".gguf") {
			t.Fatalf("expected valid URL %q, got base=%q err=%v", u, base, err)
		}
	}

	bad := []string{
		"http://huggingface.co/test/model.gguf",
		"file:///etc/passwd.gguf",
		"https://localhost/model.gguf",
		"https://127.0.0.1/model.gguf",
		"https://192.168.1.10/model.gguf",
		"https://huggingface.co/test/readme.md",
	}
	for _, u := range bad {
		if _, _, err := validateModelDownloadURL(u); err == nil {
			t.Errorf("SECURITY: expected URL %q to be rejected", u)
		}
	}
}

func TestRegisterCustomModelInConfig(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.yaml")
	initial := `globalTTL: 180
groups:
  ai-workspace-exclusive:
    swap: true
    exclusive: true
    members:
      - gemma-3-1b-q4
models:
  gemma-3-1b-q4:
    ttl: 180
    cmd: llama-server --port ${PORT} --model /models/gemma-3-1b-it-Q4_K_M.gguf
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}
	if err := registerCustomModelInConfig(cfgPath, "phi-4-mini", "Phi-4-mini-Q4_K_M.gguf", "llm"); err != nil {
		t.Fatalf("registerCustomModelInConfig failed: %v", err)
	}
	doc, err := readAIWorkspaceConfig(cfgPath)
	if err != nil {
		t.Fatalf("readAIWorkspaceConfig failed: %v", err)
	}
	if _, ok := doc.Models["phi-4-mini"]; !ok {
		t.Fatalf("expected phi-4-mini in config.yaml models")
	}
	if got := extractGGUFFilenameFromCmd(doc.Models["phi-4-mini"].Cmd); got != "Phi-4-mini-Q4_K_M.gguf" {
		t.Fatalf("unexpected filename extracted: %q", got)
	}
}
