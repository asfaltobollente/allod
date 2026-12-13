package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/asfaltobollente/allod/internal/quadlet"
	"gopkg.in/yaml.v3"
)

const aiWorkspaceImageRef = "localhost/allod-llama-swap:avx2"

var validAIModelIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

type aiModelPreset struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	URL         string `json:"url"`
	Type        string `json:"type"` // "llm" or "sd"
	SizeLabel   string `json:"size_label"`
	RAMLabel    string `json:"ram_label"`
	Description string `json:"description"`
	Badge       string `json:"badge,omitempty"`
	Preset      bool   `json:"preset"`
}

var aiWorkspacePresets = []aiModelPreset{
	{
		ID:          "gemma-3-1b-q4",
		Filename:    "gemma-3-1b-it-Q4_K_M.gguf",
		URL:         "https://huggingface.co/ggml-org/gemma-3-1b-it-GGUF/resolve/main/gemma-3-1b-it-Q4_K_M.gguf",
		Type:        "llm",
		SizeLabel:   "~806 MB",
		RAMLabel:    "~1.8 GB RAM",
		Description: "SLM veloce: chat quotidiana, riassunti e traduzioni rapide su CPU.",
		Badge:       "Veloce",
		Preset:      true,
	},
	{
		ID:          "ministral-3b-q4",
		Filename:    "Ministral-3-3B-Instruct-2512-Q4_K_M.gguf",
		URL:         "https://huggingface.co/mistralai/Ministral-3-3B-Instruct-2512-GGUF/resolve/main/Ministral-3-3B-Instruct-2512-Q4_K_M.gguf",
		Type:        "llm",
		SizeLabel:   "~2.1 GB",
		RAMLabel:    "~3.0 GB RAM",
		Description: "Modello europeo Mistral AI 3B: ottimo equilibrio qualità/velocità.",
		Badge:       "EU Mistral",
		Preset:      true,
	},
	{
		ID:          "qwen3-4b-q4",
		Filename:    "Qwen3-4B-Q4_K_M.gguf",
		URL:         "https://huggingface.co/unsloth/Qwen3-4B-GGUF/resolve/main/Qwen3-4B-Q4_K_M.gguf",
		Type:        "llm",
		SizeLabel:   "~2.5 GB",
		RAMLabel:    "~3.6 GB RAM",
		Description: "LLM 4B bilanciato per ragionamento, testi complessi e coding.",
		Badge:       "Bilanciato",
		Preset:      true,
	},
	{
		ID:          "sd-turbo",
		Filename:    "sd_turbo_q4_0.gguf",
		URL:         "https://huggingface.co/samoudi/sd-turbo-gguf/resolve/main/sd_turbo_q4_0.gguf",
		Type:        "sd",
		SizeLabel:   "~1.85 GB",
		RAMLabel:    "~4.2 GB RAM",
		Description: "Generazione immagini 512x512 in 4 step ottimizzata per CPU.",
		Badge:       "Immagini",
		Preset:      true,
	},
}

type aiModelDownloadState struct {
	ID              string `json:"id"`
	Filename        string `json:"filename"`
	Status          string `json:"status"` // "downloading", "done", "error"
	DownloadedBytes int64  `json:"downloaded_bytes"`
	TotalBytes      int64  `json:"total_bytes"`
	Error           string `json:"error,omitempty"`
}

type aiWorkspaceBuildTracker struct {
	mu       sync.Mutex
	building bool
	lastErr  string
	logs     []string
	dls      map[string]*aiModelDownloadState
}

var aiWorkspaceTracker = &aiWorkspaceBuildTracker{
	dls: make(map[string]*aiModelDownloadState),
}

func (t *aiWorkspaceBuildTracker) appendLog(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.logs = append(t.logs, line)
	if len(t.logs) > 120 {
		t.logs = t.logs[len(t.logs)-120:]
	}
}

func (t *aiWorkspaceBuildTracker) isBuilding() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.building
}

func (t *aiWorkspaceBuildTracker) statusSnapshot() (building bool, lastErr string, logs []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(t.logs))
	copy(out, t.logs)
	return t.building, t.lastErr, out
}

func (t *aiWorkspaceBuildTracker) downloadSnapshots() map[string]aiModelDownloadState {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]aiModelDownloadState, len(t.dls))
	for k, v := range t.dls {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

func isAIWorkspaceImageReady() bool {
	return exec.Command("podman", "image", "exists", aiWorkspaceImageRef).Run() == nil
}

func findAIWorkspaceModuleDir() string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join("modules", "ai-workspace"),
		"/usr/local/share/allod/modules/ai-workspace",
	}
	if home != "" {
		candidates = append([]string{
			filepath.Join(home, "allod", "modules", "ai-workspace"),
		}, candidates...)
	}
	for _, c := range candidates {
		if fi, err := os.Stat(filepath.Join(c, "Containerfile")); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// startAIWorkspaceImageBuild starts a background podman build for localhost/allod-llama-swap:avx2
// if one is not already running. When startUnitsAfter is true, it reloads systemd and starts
// ai-workspace-llama-swap and ai-workspace once the build completes.
func startAIWorkspaceImageBuild(startUnitsAfter bool) (started bool, err error) {
	modDir := findAIWorkspaceModuleDir()
	if modDir == "" {
		return false, fmt.Errorf("Containerfile di ai-workspace non trovato in modules/ai-workspace")
	}
	containerfile := filepath.Join(modDir, "Containerfile")

	aiWorkspaceTracker.mu.Lock()
	if aiWorkspaceTracker.building {
		aiWorkspaceTracker.mu.Unlock()
		return false, nil
	}
	aiWorkspaceTracker.building = true
	aiWorkspaceTracker.lastErr = ""
	aiWorkspaceTracker.logs = []string{
		fmt.Sprintf("[%s] Avvio compilazione immagine %s...", time.Now().Format("15:04:05"), aiWorkspaceImageRef),
	}
	aiWorkspaceTracker.mu.Unlock()

	go func() {
		defer func() {
			aiWorkspaceTracker.mu.Lock()
			aiWorkspaceTracker.building = false
			aiWorkspaceTracker.mu.Unlock()
		}()

		targetArch := "amd64"
		if runtime.GOARCH == "arm64" {
			targetArch = "arm64"
		}

		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()

		cmd := exec.CommandContext(ctx, "podman", "build",
			"--build-arg", "TARGETARCH="+targetArch,
			"--tag", aiWorkspaceImageRef,
			"-f", containerfile,
			modDir,
		)
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		cmd.Stderr = pw

		if errStart := cmd.Start(); errStart != nil {
			_ = pw.Close()
			aiWorkspaceTracker.mu.Lock()
			aiWorkspaceTracker.lastErr = errStart.Error()
			aiWorkspaceTracker.mu.Unlock()
			aiWorkspaceTracker.appendLog("ERROR: " + errStart.Error())
			return
		}

		go func() {
			sc := bufio.NewScanner(pr)
			sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
			for sc.Scan() {
				aiWorkspaceTracker.appendLog(sc.Text())
			}
		}()

		errWait := cmd.Wait()
		_ = pw.Close()
		if errWait != nil {
			aiWorkspaceTracker.mu.Lock()
			aiWorkspaceTracker.lastErr = errWait.Error()
			aiWorkspaceTracker.mu.Unlock()
			aiWorkspaceTracker.appendLog("BUILD FAILED: " + errWait.Error())
			return
		}

		aiWorkspaceTracker.appendLog(fmt.Sprintf("[%s] Build %s completata con successo.", time.Now().Format("15:04:05"), aiWorkspaceImageRef))
		if startUnitsAfter {
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
			_ = exec.Command("systemctl", "--user", "reset-failed").Run()
			if out, errS := exec.Command("systemctl", "--user", "start", "ai-workspace-llama-swap").CombinedOutput(); errS != nil {
				aiWorkspaceTracker.appendLog("Avvio ai-workspace-llama-swap: " + strings.TrimSpace(string(out)))
			}
			if out, errM := exec.Command("systemctl", "--user", "start", "ai-workspace").CombinedOutput(); errM != nil {
				aiWorkspaceTracker.appendLog("Avvio ai-workspace: " + strings.TrimSpace(string(out)))
			} else {
				aiWorkspaceTracker.appendLog("Moduli ai-workspace-llama-swap e ai-workspace avviati.")
			}
		}
	}()

	return true, nil
}

func aiWorkspaceModelsDir() string {
	return filepath.Join(quadlet.ResolvedStorageBaseDir(), "ai-workspace", "models")
}

func aiWorkspaceConfigPath() string {
	return filepath.Join(quadlet.ResolvedStorageBaseDir(), "ai-workspace", "config", "config.yaml")
}

// validateModelDownloadURL allows only HTTPS URLs pointing to non-private hosts and .gguf files.
func validateModelDownloadURL(rawURL string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, "", fmt.Errorf("URL non valido")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, "", fmt.Errorf("sono consentiti solo URL HTTPS")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, "", fmt.Errorf("host non consentito: %s", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return nil, "", fmt.Errorf("indirizzo IP locale/privato non consentito")
		}
	}
	base := filepath.Base(u.Path)
	if base == "" || base == "." || base == "/" || !strings.HasSuffix(strings.ToLower(base), ".gguf") {
		return nil, "", fmt.Errorf("l'URL deve puntare a un file .gguf")
	}
	if !validAIModelIDRegex.MatchString(base) {
		return nil, "", fmt.Errorf("nome file non valido: %s", base)
	}
	return u, base, nil
}

type llamaSwapConfigDoc struct {
	HealthCheckTimeout int            `yaml:"healthCheckTimeout,omitempty"`
	StartPort          int            `yaml:"startPort,omitempty"`
	LogLevel           string         `yaml:"logLevel,omitempty"`
	GlobalTTL          int            `yaml:"globalTTL,omitempty"`
	UnloadTimeout      int            `yaml:"unloadTimeout,omitempty"`
	Groups             map[string]any `yaml:"groups,omitempty"`
	Models             map[string]struct {
		TTL           int    `yaml:"ttl,omitempty"`
		CheckEndpoint string `yaml:"checkEndpoint,omitempty"`
		Cmd           string `yaml:"cmd"`
	} `yaml:"models"`
}

func readAIWorkspaceConfig(cfgPath string) (*llamaSwapConfigDoc, error) {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	var doc llamaSwapConfigDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func registerCustomModelInConfig(cfgPath, modelID, filename, modelType string) error {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if doc == nil {
		doc = make(map[string]any)
	}

	groups, _ := doc["groups"].(map[string]any)
	if groups == nil {
		groups = make(map[string]any)
		doc["groups"] = groups
	}
	grp, _ := groups["ai-workspace-exclusive"].(map[string]any)
	if grp == nil {
		grp = map[string]any{
			"swap":      true,
			"exclusive": true,
			"members":   []any{},
		}
		groups["ai-workspace-exclusive"] = grp
	}
	var members []any
	if existing, ok := grp["members"].([]any); ok {
		members = existing
	}
	foundMember := false
	for _, m := range members {
		if fmt.Sprint(m) == modelID {
			foundMember = true
			break
		}
	}
	if !foundMember {
		members = append(members, modelID)
	}
	grp["members"] = members

	models, _ := doc["models"].(map[string]any)
	if models == nil {
		models = make(map[string]any)
		doc["models"] = models
	}
	if modelType == "sd" {
		models[modelID] = map[string]any{
			"ttl":           180,
			"checkEndpoint": "/",
			"cmd":           fmt.Sprintf("sd-server --listen-ip 127.0.0.1 --listen-port ${PORT} -m /models/%s --steps 4 --cfg-scale 1.0 --sampling-method euler_a -W 512 -H 512 --threads 3", filename),
		}
	} else {
		models[modelID] = map[string]any{
			"ttl": 180,
			"cmd": fmt.Sprintf("llama-server --host 127.0.0.1 --port ${PORT} --model /models/%s --ctx-size 4096 --threads 3 --threads-batch 4", filename),
		}
	}

	out, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, out, 0644); err != nil {
		cmd := exec.Command("podman", "unshare", "sh", "-c", fmt.Sprintf("cat > '%s' && chmod 0644 '%s'", cfgPath, cfgPath))
		cmd.Stdin = strings.NewReader(string(out))
		return cmd.Run()
	}
	return nil
}

func extractGGUFFilenameFromCmd(cmdStr string) string {
	for _, field := range strings.Fields(cmdStr) {
		if strings.HasPrefix(field, "/models/") && strings.HasSuffix(strings.ToLower(field), ".gguf") {
			return filepath.Base(field)
		}
	}
	return ""
}

func moveFileToModelsDir(srcTemp, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err == nil {
		if errR := os.Rename(srcTemp, destPath); errR == nil {
			_ = os.Chmod(destPath, 0644)
			return nil
		}
		if in, errI := os.Open(srcTemp); errI == nil {
			out, errO := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
			if errO == nil {
				_, errCopy := io.Copy(out, in)
				_ = out.Close()
				_ = in.Close()
				if errCopy == nil {
					_ = os.Remove(srcTemp)
					return nil
				}
			} else {
				_ = in.Close()
			}
		}
	}

	// Fallback when /models is owned by a container subuid (e.g. 100998)
	cmd := exec.Command("podman", "unshare", "sh", "-c",
		fmt.Sprintf("mkdir -p '%s' && cp '%s' '%s' && chmod 0644 '%s'",
			filepath.Dir(destPath), srcTemp, destPath, destPath))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	_ = os.Remove(srcTemp)
	return nil
}

func handleAIWorkspaceModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Metodo non consentito"})
		return
	}

	modelsDir := aiWorkspaceModelsDir()
	cfgPath := aiWorkspaceConfigPath()

	type modelRow struct {
		ID              string `json:"id"`
		Filename        string `json:"filename"`
		Type            string `json:"type"`
		SizeLabel       string `json:"size_label"`
		RAMLabel        string `json:"ram_label"`
		Description     string `json:"description"`
		Badge           string `json:"badge,omitempty"`
		Preset          bool   `json:"preset"`
		Installed       bool   `json:"installed"`
		InstalledBytes  int64  `json:"installed_bytes"`
		InstalledHuman  string `json:"installed_human"`
		Downloading     bool   `json:"downloading"`
		DownloadedBytes int64  `json:"downloaded_bytes"`
		TotalBytes      int64  `json:"total_bytes"`
		Error           string `json:"error,omitempty"`
	}

	dls := aiWorkspaceTracker.downloadSnapshots()
	rows := make([]modelRow, 0, len(aiWorkspacePresets)+4)
	seenIDs := make(map[string]bool)

	checkInstalled := func(filename string) (bool, int64) {
		if filename == "" {
			return false, 0
		}
		if fi, err := os.Stat(filepath.Join(modelsDir, filename)); err == nil && !fi.IsDir() {
			return true, fi.Size()
		}
		return false, 0
	}

	for _, p := range aiWorkspacePresets {
		seenIDs[p.ID] = true
		inst, sizeB := checkInstalled(p.Filename)
		dl, hasDL := dls[p.ID]
		row := modelRow{
			ID:          p.ID,
			Filename:    p.Filename,
			Type:        p.Type,
			SizeLabel:   p.SizeLabel,
			RAMLabel:    p.RAMLabel,
			Description: p.Description,
			Badge:       p.Badge,
			Preset:      true,
			Installed:   inst,
		}
		if inst {
			row.InstalledBytes = sizeB
			row.InstalledHuman = formatBytes(sizeB)
		}
		if hasDL {
			row.Downloading = dl.Status == "downloading"
			row.DownloadedBytes = dl.DownloadedBytes
			row.TotalBytes = dl.TotalBytes
			row.Error = dl.Error
		}
		rows = append(rows, row)
	}

	if cfg, err := readAIWorkspaceConfig(cfgPath); err == nil {
		for id, m := range cfg.Models {
			if seenIDs[id] {
				continue
			}
			fn := extractGGUFFilenameFromCmd(m.Cmd)
			inst, sizeB := checkInstalled(fn)
			mType := "llm"
			if strings.Contains(m.Cmd, "sd-server") {
				mType = "sd"
			}
			dl, hasDL := dls[id]
			row := modelRow{
				ID:          id,
				Filename:    fn,
				Type:        mType,
				SizeLabel:   "Custom GGUF",
				RAMLabel:    "<= 5.5 GB",
				Description: "Modello personalizzato configurato in config.yaml",
				Badge:       "Custom",
				Preset:      false,
				Installed:   inst,
			}
			if inst {
				row.InstalledBytes = sizeB
				row.InstalledHuman = formatBytes(sizeB)
			}
			if hasDL {
				row.Downloading = dl.Status == "downloading"
				row.DownloadedBytes = dl.DownloadedBytes
				row.TotalBytes = dl.TotalBytes
				row.Error = dl.Error
			}
			rows = append(rows, row)
		}
	}

	building, buildErr, buildLogs := aiWorkspaceTracker.statusSnapshot()
	json.NewEncoder(w).Encode(PanelResponse{
		Status: "ok",
		Data: map[string]interface{}{
			"image_ref":      aiWorkspaceImageRef,
			"image_ready":    isAIWorkspaceImageReady(),
			"image_building": building,
			"build_error":    buildErr,
			"build_logs":     buildLogs,
			"models_dir":     modelsDir,
			"models":         rows,
		},
	})
}

func handleAIWorkspaceModelDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Metodo non consentito"})
		return
	}

	var req struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Type string `json:"type"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Richiesta JSON non valida"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if !validAIModelIDRegex.MatchString(req.ID) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "ID modello non valido"})
		return
	}

	var targetURL, targetFilename, modelType string
	isPreset := false
	for _, p := range aiWorkspacePresets {
		if p.ID == req.ID {
			targetURL = p.URL
			targetFilename = p.Filename
			modelType = p.Type
			isPreset = true
			break
		}
	}
	if !isPreset {
		u, base, errU := validateModelDownloadURL(req.URL)
		if errU != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: errU.Error()})
			return
		}
		targetURL = u.String()
		targetFilename = base
		modelType = "llm"
		if req.Type == "sd" {
			modelType = "sd"
		}
	}

	aiWorkspaceTracker.mu.Lock()
	if cur, ok := aiWorkspaceTracker.dls[req.ID]; ok && cur.Status == "downloading" {
		aiWorkspaceTracker.mu.Unlock()
		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: fmt.Sprintf("Download di %s già in corso...", req.ID)})
		return
	}
	state := &aiModelDownloadState{
		ID:       req.ID,
		Filename: targetFilename,
		Status:   "downloading",
	}
	aiWorkspaceTracker.dls[req.ID] = state
	aiWorkspaceTracker.mu.Unlock()

	quadlet.EnsureStorageDirectories("ai-workspace")

	go func() {
		setErr := func(msg string) {
			aiWorkspaceTracker.mu.Lock()
			state.Status = "error"
			state.Error = msg
			aiWorkspaceTracker.mu.Unlock()
		}

		client := &http.Client{Timeout: 0}
		resp, err := client.Get(targetURL)
		if err != nil {
			setErr(err.Error())
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			setErr(fmt.Sprintf("HTTP %d da Hugging Face", resp.StatusCode))
			return
		}

		aiWorkspaceTracker.mu.Lock()
		state.TotalBytes = resp.ContentLength
		aiWorkspaceTracker.mu.Unlock()

		tmpFile, errTmp := os.CreateTemp("", "allod-gguf-*.part")
		if errTmp != nil {
			setErr(errTmp.Error())
			return
		}
		tmpPath := tmpFile.Name()
		defer os.Remove(tmpPath)

		buf := make([]byte, 256*1024)
		for {
			n, errR := resp.Body.Read(buf)
			if n > 0 {
				if _, errW := tmpFile.Write(buf[:n]); errW != nil {
					_ = tmpFile.Close()
					setErr(errW.Error())
					return
				}
				aiWorkspaceTracker.mu.Lock()
				state.DownloadedBytes += int64(n)
				aiWorkspaceTracker.mu.Unlock()
			}
			if errR == io.EOF {
				break
			}
			if errR != nil {
				_ = tmpFile.Close()
				setErr(errR.Error())
				return
			}
		}
		if errClose := tmpFile.Close(); errClose != nil {
			setErr(errClose.Error())
			return
		}

		destPath := filepath.Join(aiWorkspaceModelsDir(), targetFilename)
		if errMove := moveFileToModelsDir(tmpPath, destPath); errMove != nil {
			setErr(errMove.Error())
			return
		}

		if !isPreset {
			if errReg := registerCustomModelInConfig(aiWorkspaceConfigPath(), req.ID, targetFilename, modelType); errReg != nil {
				setErr("Scaricato ma errore registrazione config.yaml: " + errReg.Error())
				return
			}
		}

		aiWorkspaceTracker.mu.Lock()
		state.Status = "done"
		state.Error = ""
		aiWorkspaceTracker.mu.Unlock()
	}()

	json.NewEncoder(w).Encode(PanelResponse{
		Status:  "ok",
		Message: fmt.Sprintf("Download di %s avviato in background!", req.ID),
	})
}

func handleAIWorkspaceModelDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Metodo non consentito"})
		return
	}

	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Richiesta JSON non valida"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if !validAIModelIDRegex.MatchString(req.ID) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "ID modello non valido"})
		return
	}

	var targetFilename string
	for _, p := range aiWorkspacePresets {
		if p.ID == req.ID {
			targetFilename = p.Filename
			break
		}
	}
	if targetFilename == "" {
		if cfg, err := readAIWorkspaceConfig(aiWorkspaceConfigPath()); err == nil {
			if m, ok := cfg.Models[req.ID]; ok {
				targetFilename = extractGGUFFilenameFromCmd(m.Cmd)
			}
		}
	}
	if targetFilename == "" {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "File modello non trovato"})
		return
	}

	targetPath := filepath.Join(aiWorkspaceModelsDir(), filepath.Base(targetFilename))
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		if out, errU := exec.Command("podman", "unshare", "rm", "-f", targetPath).CombinedOutput(); errU != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Impossibile eliminare il file: %v (%s)", errU, strings.TrimSpace(string(out)))})
			return
		}
	}

	aiWorkspaceTracker.mu.Lock()
	delete(aiWorkspaceTracker.dls, req.ID)
	aiWorkspaceTracker.mu.Unlock()

	json.NewEncoder(w).Encode(PanelResponse{
		Status:  "ok",
		Message: fmt.Sprintf("Modello %s (%s) rimosso dal disco.", req.ID, targetFilename),
	})
}

func handleAIWorkspaceBuildImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Metodo non consentito"})
		return
	}
	started, err := startAIWorkspaceImageBuild(true)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
		return
	}
	msg := "Compilazione immagine già in corso in background..."
	if started {
		msg = "Compilazione immagine CPU AVX2 avviata in background."
	}
	json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: msg})
}
