package quadlet

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/asfaltobollente/allod/internal/helper"
	"github.com/asfaltobollente/allod/internal/manifest"
)

// GenerateResult holds one or more generated Quadlet unit files for a module.
type GenerateResult struct {
	// Files maps filename (e.g. "photos.container") to file content.
	Files map[string]string
	// IsNative is true for modules that run on the host without a container image.
	IsNative bool
}

// Generate produces the Quadlet unit files for a module.
// For multi-image modules it generates one .container per image.
// For native modules (no images) it generates a .service unit instead.
func Generate(modID string, m *manifest.Manifest, levelName string) (*GenerateResult, error) {
	if levelName == "off" {
		return &GenerateResult{Files: map[string]string{}}, nil
	}

	level, exists := m.Levels[levelName]
	if !exists {
		return nil, fmt.Errorf("level %s not found in manifest for %s", levelName, modID)
	}

	result := &GenerateResult{Files: make(map[string]string)}

	EnsureStorageDirectories(modID)

	if modID == "network" {
		// Network (NetBird) is managed at the system level by allod-helperd
		// because WireGuard tunnel interfaces require root host capabilities.
		return &GenerateResult{Files: map[string]string{}}, nil
	}

	if len(m.Images) == 0 {
		// Native module: generate a .service unit instead of .container
		result.IsNative = true
		content := generateService(modID, m, level)
		result.Files[modID+".service"] = content
		return result, nil
	}

	if len(m.Images) == 1 {
		// Single-image module: generate one .container with ports
		content := generateContainer(modID, m, m.Images[0], level, true)
		result.Files[modID+".container"] = content
		return result, nil
	}

	// Multi-image module: generate one .container per image
	for i, img := range m.Images {
		isPrimary := (i == 0)
		suffix := ""
		if !isPrimary {
			suffix = "-" + imageShortName(img.Ref)
		}
		filename := modID + suffix + ".container"
		content := generateContainer(modID+suffix, m, img, level, isPrimary)
		result.Files[filename] = content
	}
	if modID == "ai-workspace" {
		result.Files["ai-workspace-internal.network"] = GenerateAIWorkspaceInternalNetwork()
	}

	return result, nil
}

const (
	legacyCloudPostgresPassword  = "allod_secure_pass"
	legacyPhotosPostgresPassword = "postgres"
)

func generateRandomPassword(length int) (string, error) {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	for i, b := range bytes {
		bytes[i] = charset[b%byte(len(charset))]
	}
	return string(bytes), nil
}

// IsGatewayModule returns true if the module's HTTP traffic is handled and terminated by the Allod TLS Gateway.
func IsGatewayModule(modID string) bool {
	switch modID {
	case "passwords", "photos", "cloud", "media", "search", "odysseus", "ai-workspace":
		return true
	default:
		return false
	}
}

func imageShortName(ref string) string {
	parts := strings.Split(ref, "/")
	shortName := parts[len(parts)-1]
	return strings.TrimPrefix(shortName, "allod-")
}

// GetInternalPort returns the loopback internal port where the module container listens behind the TLS Gateway.
func GetInternalPort(externalPort int) int {
	if externalPort < 10000 {
		return externalPort + 10000
	}
	return externalPort + 20000
}

func formatChmodMode(perm os.FileMode) string {
	mode := perm.Perm()
	if perm&os.ModeSetgid != 0 {
		return fmt.Sprintf("2%03o", mode)
	}
	return fmt.Sprintf("%04o", mode)
}

// formatQuadletExecArgs joins Exec arguments for systemd Quadlet, quoting empty or whitespace-containing args.
func formatQuadletExecArgs(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" {
			out[i] = `""`
		} else if strings.ContainsAny(a, " \t\n\"") {
			out[i] = fmt.Sprintf("%q", a)
		} else {
			out[i] = a
		}
	}
	return strings.Join(out, " ")
}

func chmodSecretFile(secFile string) {
	_ = os.Chmod(secFile, 0640)
	_ = exec.Command("chgrp", "allod", secFile).Run()
	_ = exec.Command("sg", "allod", "-c", fmt.Sprintf("chmod 0640 '%s'", secFile)).Run()
	_ = exec.Command("podman", "unshare", "chmod", "0640", secFile).Run()
}

func createSecretDirWithFallback(secDir string) {
	createDirWithFallback(secDir, 0750|os.ModeSetgid)
	_ = exec.Command("chgrp", "allod", secDir).Run()
}

func ensureModuleSecret(module, key, legacyValue string) error {
	resBaseDir := ResolvedStorageBaseDir()
	createDirWithFallback(filepath.Join(resBaseDir, module), 0775)
	secDir := filepath.Join(resBaseDir, module, "secrets")
	createSecretDirWithFallback(secDir)
	secFile := filepath.Join(secDir, key+".env")
	if fi, err := os.Stat(secFile); err == nil && fi.Size() > 0 {
		chmodSecretFile(secFile)
		return nil
	}

	dbDir := filepath.Join(resBaseDir, module, "postgres")
	isLegacy := false
	if entries, err := os.ReadDir(dbDir); err == nil && len(entries) > 0 {
		isLegacy = true
	}

	var password string
	if isLegacy {
		password = legacyValue
		log.Printf("NOTICE: migrating existing %s database using legacy credentials to %s; consider rotating password", module, secFile)
	} else {
		genPass, err := generateRandomPassword(32)
		if err != nil {
			return fmt.Errorf("failed to generate random secret for %s/%s: %w", module, key, err)
		}
		password = genPass
	}

	var envContent string
	switch module {
	case "cloud":
		envContent = fmt.Sprintf("POSTGRES_HOST=cloud-postgres\nPOSTGRES_DB=nextcloud\nPOSTGRES_USER=nextcloud\nPOSTGRES_PASSWORD=%s\n", password)
	case "photos":
		envContent = fmt.Sprintf("DB_HOSTNAME=photos-postgres\nDB_DATABASE_NAME=immich\nDB_USERNAME=postgres\nDB_PASSWORD=%s\nREDIS_HOSTNAME=photos-valkey\nPOSTGRES_DB=immich\nPOSTGRES_USER=postgres\nPOSTGRES_PASSWORD=%s\nPOSTGRES_INITDB_ARGS=--data-checksums\n", password, password)
	default:
		envContent = fmt.Sprintf("PASSWORD=%s\n", password)
	}

	return writeFileWithFallback(secFile, []byte(envContent), 0640)
}

func ensureOdysseusSecret() error {
	resBaseDir := ResolvedStorageBaseDir()
	createDirWithFallback(filepath.Join(resBaseDir, "odysseus"), 0775)
	secDir := filepath.Join(resBaseDir, "odysseus", "secrets")
	createSecretDirWithFallback(secDir)

	for _, sub := range []string{"models", "local", "chroma", "data", "logs"} {
		subDir := filepath.Join(resBaseDir, "odysseus", sub)
		createDirWithFallback(subDir, 0777)
		_ = os.Chmod(subDir, 0777)
		_ = exec.Command("chmod", "-R", "0777", subDir).Run()
		_ = exec.Command("podman", "unshare", "chmod", "-R", "0777", subDir).Run()
	}

	secFile := filepath.Join(secDir, "odysseus.env")
	if fi, err := os.Stat(secFile); err == nil && fi.Size() > 0 {
		chmodSecretFile(secFile)
		return nil
	}

	defaultContent := `# Odysseus AI Workspace Configuration for Allod
# NOTE: Local CPU inference is disabled on this server node.
# Connect to an external GPU Workstation in your LAN/Mesh or to Cloud APIs.

# 1. External GPU Workstation (e.g. Ollama on LAN, http://192.168.1.100:11434)
OLLAMA_BASE_URL=

# 2. Cloud API Keys (optional if using LAN Ollama)
OPENAI_API_KEY=
ANTHROPIC_API_KEY=
DEEPSEEK_API_KEY=
OPENROUTER_API_KEY=

# Internal Container Infrastructure (Allod Rootless Podman Network)
CHROMADB_HOST=odysseus-chroma
CHROMADB_PORT=8000
SEARXNG_INSTANCE=http://odysseus-searxng:8080
DATABASE_URL=sqlite:///./data/app.db
AUTH_ENABLED=true
ODYSSEUS_ADMIN_USER=admin

# Lightweight Local Embeddings (ONNX CPU, low footprint)
FASTEMBED_MODEL=sentence-transformers/all-MiniLM-L6-v2
`
	return writeFileWithFallback(secFile, []byte(defaultContent), 0640)
}

func ensurePasswordsSecret() error {
	resBaseDir := ResolvedStorageBaseDir()
	createDirWithFallback(filepath.Join(resBaseDir, "passwords"), 0775)
	ensureDirIfMissingWithFallback(filepath.Join(resBaseDir, "passwords", "data"), 0755)
	secDir := filepath.Join(resBaseDir, "passwords", "secrets")
	createSecretDirWithFallback(secDir)
	secFile := filepath.Join(secDir, "vaultwarden.env")
	if fi, err := os.Stat(secFile); err == nil && fi.Size() > 0 {
		chmodSecretFile(secFile)
		return nil
	}

	adminToken, err := generateRandomPassword(48)
	if err != nil {
		adminToken = "allod_admin_vaultwarden_token"
	}

	defaultContent := fmt.Sprintf(`# Vaultwarden Password Manager Configuration for Allod
# Compatible with Bitwarden clients (Mobile, Browser extensions, Desktop)

# Note: Bitwarden clients require HTTPS (WebCrypto API) to log in.
# Access via NetBird Sovereign Mesh, local reverse proxy, or localhost.

SIGNUPS_ALLOWED=true
INVITATIONS_ALLOWED=true
WEBSOCKET_ENABLED=true
ROCKET_PORT=80

# Admin Token for the /admin dashboard:
ADMIN_TOKEN=%s
`, adminToken)

	return writeFileWithFallback(secFile, []byte(defaultContent), 0640)
}

func ensureSearchConfig() error {
	resBaseDir := ResolvedStorageBaseDir()
	cfgDir := filepath.Join(resBaseDir, "search", "config")
	secDir := filepath.Join(resBaseDir, "search", "secrets")
	valkeyDir := filepath.Join(resBaseDir, "search", "valkey")
	createDirWithFallback(filepath.Join(resBaseDir, "search"), 0775)
	ensureDirIfMissingWithFallback(cfgDir, 0755)
	createSecretDirWithFallback(secDir)
	ensureDirIfMissingWithFallback(valkeyDir, 0755)

	secKeyFile := filepath.Join(secDir, "searxng.env")
	if fi, err := os.Stat(secKeyFile); err == nil && fi.Size() > 0 {
		chmodSecretFile(secKeyFile)
	} else {
		secretKeyBytes := make([]byte, 32)
		_, _ = rand.Read(secretKeyBytes)
		secretHex := fmt.Sprintf("%x", secretKeyBytes)
		content := fmt.Sprintf("SEARXNG_SECRET=%s\n", secretHex)
		_ = writeFileWithFallback(secKeyFile, []byte(content), 0640)
	}

	settingsFile := filepath.Join(cfgDir, "settings.yml")
	if fi, err := os.Stat(settingsFile); err == nil && fi.Size() > 0 {
		if err := os.Chmod(settingsFile, 0640); err != nil {
			_ = exec.Command("podman", "unshare", "chmod", "0640", settingsFile).Run()
		}
	} else {
		secretKeyBytes := make([]byte, 32)
		_, _ = rand.Read(secretKeyBytes)
		secretHex := fmt.Sprintf("%x", secretKeyBytes)
		defaultSettings := fmt.Sprintf(`# SearXNG configuration for Allod
use_default_settings: true
general:
  debug: false
  instance_name: "Allod Search"
server:
  secret_key: "%s"
  limiter: false
  bind_address: "0.0.0.0"
  port: 8080
redis:
  url: "redis://search-valkey:6379/0"
search:
  safe_search: 0
  autocomplete: "google"
ui:
  infinite_scroll: true
`, secretHex)
		_ = writeFileWithFallback(settingsFile, []byte(defaultSettings), 0640)
	}

	valkeyConfFile := filepath.Join(valkeyDir, "valkey.conf")
	if fi, err := os.Stat(valkeyConfFile); err != nil || fi.Size() == 0 {
		valkeyConf := "# Allod Search: ephemeral in-memory Valkey cache (no RDB/AOF disk persistence)\nsave \"\"\nappendonly no\n"
		_ = writeFileWithFallback(valkeyConfFile, []byte(valkeyConf), 0644)
	}
	return nil
}

func ensureAIWorkspaceConfig() error {
	resBaseDir := ResolvedStorageBaseDir()
	base := filepath.Join(resBaseDir, "ai-workspace")
	cfgDir := filepath.Join(base, "config")
	secDir := filepath.Join(base, "secrets")
	createDirWithFallback(base, 0775)
	ensureDirIfMissingWithFallback(filepath.Join(base, "data"), 0755)
	ensureDirIfMissingWithFallback(filepath.Join(base, "models"), 0755)
	ensureDirIfMissingWithFallback(cfgDir, 0755)
	createSecretDirWithFallback(secDir)

	envFile := filepath.Join(secDir, "ai-workspace.env")
	if fi, err := os.Stat(envFile); err == nil && fi.Size() > 0 {
		chmodSecretFile(envFile)
	} else {
		secretHex, err := generateRandomHex(32)
		if err != nil {
			secretHex = "allod_ai_workspace_webui_secret_key_change_me"
		}
		_ = writeFileWithFallback(envFile, []byte(helper.BuildAIWorkspaceEnv(secretHex)), 0640)
	}

	cfgFile := filepath.Join(cfgDir, "config.yaml")
	if fi, err := os.Stat(cfgFile); err != nil || fi.Size() == 0 {
		_ = writeFileWithFallback(cfgFile, []byte(helper.DefaultAIWorkspaceConfigYAML()), 0644)
	}
	return nil
}

func generateRandomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// ensureDirIfMissingWithFallback creates path only when absent, never overwriting
// existing container subuid ownership or strict container permissions (e.g. Postgres 0700).
func ensureDirIfMissingWithFallback(path string, perm os.FileMode) {
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		return
	}
	createDirWithFallback(path, perm)
}

func createDirWithFallback(path string, perm os.FileMode) {
	modeStr := formatChmodMode(perm)
	fallbackGroup := "allod-data"
	if perm.Perm()&0027 == 0 {
		fallbackGroup = "allod"
	}
	if err := os.MkdirAll(path, perm); err != nil {
		_ = exec.Command("sg", fallbackGroup, "-c", fmt.Sprintf("mkdir -p '%s' && chmod %s '%s'", path, modeStr, path)).Run()
		_ = exec.Command("podman", "unshare", "mkdir", "-p", path).Run()
		_ = exec.Command("podman", "unshare", "chmod", modeStr, path).Run()
	} else {
		if err := os.Chmod(path, perm); err != nil {
			_ = exec.Command("sg", fallbackGroup, "-c", fmt.Sprintf("chmod %s '%s'", modeStr, path)).Run()
			_ = exec.Command("podman", "unshare", "chmod", modeStr, path).Run()
		}
	}
}

func writeFileWithFallback(path string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "secrets" {
		createSecretDirWithFallback(dir)
	} else {
		ensureDirIfMissingWithFallback(dir, 0755)
	}
	modeStr := formatChmodMode(perm)
	fallbackGroup := "allod-data"
	if perm.Perm()&0027 == 0 || filepath.Base(dir) == "secrets" {
		fallbackGroup = "allod"
	}
	if err := os.WriteFile(path, content, perm); err != nil {
		// Fallback 1: write via sg
		cmd := exec.Command("sg", fallbackGroup, "-c", fmt.Sprintf("cat > '%s' && chmod %s '%s'", path, modeStr, path))
		cmd.Stdin = bytes.NewReader(content)
		if errSG := cmd.Run(); errSG != nil {
			// Fallback 2: write via podman unshare
			cmd2 := exec.Command("podman", "unshare", "sh", "-c", fmt.Sprintf("cat > '%s' && chmod %s '%s'", path, modeStr, path))
			cmd2.Stdin = bytes.NewReader(content)
			if errPodman := cmd2.Run(); errPodman != nil {
				return fmt.Errorf("failed to write %s: %v (sg: %v, podman: %v)", path, err, errSG, errPodman)
			}
		}
	} else {
		if err := os.Chmod(path, perm); err != nil {
			_ = exec.Command("sg", fallbackGroup, "-c", fmt.Sprintf("chmod %s '%s'", modeStr, path)).Run()
			_ = exec.Command("podman", "unshare", "chmod", modeStr, path).Run()
		}
	}
	if filepath.Base(dir) == "secrets" {
		_ = exec.Command("chgrp", "allod", path).Run()
	}
	return nil
}

// EnsureStorageDirectories creates all host volume mount paths with secure group-accessible permissions.
func EnsureStorageDirectories(modID string) {
	// Try delegating to allod-helperd (root) if available to guarantee correct 2775 root:allod-data permissions
	client := helper.Client{SocketPath: "/run/allod/helper.sock"}
	res, err := client.Execute("storage.prepare_module", map[string]interface{}{"module": modID}, false)
	if err != nil || !res.Ok {
		client.SocketPath = "allod-helper.sock"
		res, err = client.Execute("storage.prepare_module", map[string]interface{}{"module": modID}, false)
	}
	if err != nil || !res.Ok {
		// Compatibility fallback for existing running helper daemon: storage.scan_datasets invokes AutoHealStoragePermissions as root!
		client.SocketPath = "/run/allod/helper.sock"
		if res, err = client.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false); err != nil || !res.Ok {
			client.SocketPath = "allod-helper.sock"
			_, _ = client.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false)
		}
	}

	baseDir := ResolvedStorageBaseDir()
	var dirs []string
	switch modID {
	case "cloud":
		dirs = []string{
			filepath.Join(baseDir, "cloud"),
			filepath.Join(baseDir, "cloud", "html"),
			filepath.Join(baseDir, "cloud", "data"),
			filepath.Join(baseDir, "cloud", "postgres"),
			filepath.Join(baseDir, "cloud", "secrets"),
		}
	case "photos":
		dirs = []string{
			filepath.Join(baseDir, "photos"),
			filepath.Join(baseDir, "photos", "upload"),
			filepath.Join(baseDir, "photos", "postgres"),
			filepath.Join(baseDir, "photos", "valkey"),
			filepath.Join(baseDir, "photos", "secrets"),
		}
	case "backup":
		dirs = []string{
			filepath.Join(baseDir, "backup"),
			filepath.Join(baseDir, "backup", "vault"),
		}
	case "shares":
		dirs = []string{
			filepath.Join(baseDir, "shares"),
			filepath.Join(baseDir, "shares", "public"),
			filepath.Join(baseDir, "shares", "public", "film"),
			filepath.Join(baseDir, "shares", "public", "musica"),
			filepath.Join(baseDir, "shares", "public", "serie"),
			filepath.Join(baseDir, "shares", "public", "movies"),
			filepath.Join(baseDir, "shares", "public", "tv"),
			filepath.Join(baseDir, "shares", "public", "music"),
		}
	case "media":
		dirs = []string{
			filepath.Join(baseDir, "media"),
			filepath.Join(baseDir, "media", "data"),
			filepath.Join(baseDir, "media", "cache"),
			filepath.Join(baseDir, "media", "config"),
			filepath.Join(baseDir, "shares"),
			filepath.Join(baseDir, "shares", "public"),
			filepath.Join(baseDir, "shares", "public", "film"),
			filepath.Join(baseDir, "shares", "public", "musica"),
			filepath.Join(baseDir, "shares", "public", "serie"),
			filepath.Join(baseDir, "shares", "public", "movies"),
			filepath.Join(baseDir, "shares", "public", "tv"),
			filepath.Join(baseDir, "shares", "public", "music"),
			filepath.Join(baseDir, "shares", "media", "movies"),
			filepath.Join(baseDir, "shares", "media", "tv"),
			filepath.Join(baseDir, "shares", "media", "music"),
			filepath.Join(baseDir, "shares", "movies"),
			filepath.Join(baseDir, "shares", "tv"),
			filepath.Join(baseDir, "shares", "music"),
			filepath.Join(baseDir, "shares", "film"),
			filepath.Join(baseDir, "shares", "musica"),
		}
	case "network":
		dirs = []string{
			filepath.Join(baseDir, "network"),
			filepath.Join(baseDir, "network", "netbird"),
			filepath.Join(baseDir, "network", "secrets"),
		}
	case "odysseus":
		dirs = []string{
			filepath.Join(baseDir, "odysseus"),
			filepath.Join(baseDir, "odysseus", "data"),
			filepath.Join(baseDir, "odysseus", "logs"),
			filepath.Join(baseDir, "odysseus", "chroma"),
			filepath.Join(baseDir, "odysseus", "secrets"),
			filepath.Join(baseDir, "odysseus", "models"),
			filepath.Join(baseDir, "odysseus", "local"),
		}
	case "passwords":
		dirs = []string{
			filepath.Join(baseDir, "passwords"),
			filepath.Join(baseDir, "passwords", "data"),
			filepath.Join(baseDir, "passwords", "secrets"),
		}
	case "search":
		dirs = []string{
			filepath.Join(baseDir, "search"),
			filepath.Join(baseDir, "search", "config"),
			filepath.Join(baseDir, "search", "valkey"),
			filepath.Join(baseDir, "search", "secrets"),
		}
	case "ai-workspace":
		dirs = []string{
			filepath.Join(baseDir, "ai-workspace"),
			filepath.Join(baseDir, "ai-workspace", "data"),
			filepath.Join(baseDir, "ai-workspace", "models"),
			filepath.Join(baseDir, "ai-workspace", "config"),
			filepath.Join(baseDir, "ai-workspace", "secrets"),
		}
	default:
		dirs = []string{
			filepath.Join(baseDir, modID),
		}
	}

	for _, d := range dirs {
		switch {
		case filepath.Base(d) == "secrets":
			createSecretDirWithFallback(d)
		case d == filepath.Join(baseDir, modID) || d == filepath.Join(baseDir, "shares") || strings.HasPrefix(d, filepath.Join(baseDir, "shares")+string(filepath.Separator)):
			createDirWithFallback(d, 0775)
		default:
			ensureDirIfMissingWithFallback(d, 0755)
		}
	}

	switch modID {
	case "cloud":
		_ = ensureModuleSecret("cloud", "postgres", legacyCloudPostgresPassword)
	case "photos":
		_ = ensureModuleSecret("photos", "postgres", legacyPhotosPostgresPassword)
	case "network":
		netSecretsDir := filepath.Join(baseDir, "network", "secrets")
		netbirdEnv := filepath.Join(netSecretsDir, "netbird.env")
		if _, err := os.Stat(netbirdEnv); err != nil {
			defaultNetBirdEnv := "# NetBird Sovereign Mesh Configuration\nNB_SETUP_KEY=\nNB_MANAGEMENT_URL=\n"
			_ = writeFileWithFallback(netbirdEnv, []byte(defaultNetBirdEnv), 0600)
		}
	case "odysseus":
		_ = ensureOdysseusSecret()
	case "passwords":
		_ = ensurePasswordsSecret()
	case "search":
		_ = ensureSearchConfig()
	case "ai-workspace":
		_ = ensureAIWorkspaceConfig()
	}
}

// StorageBaseDir determines the root directory for persistent module volumes.
// If /mnt/allod-storage (the Btrfs NAS pool) exists, it is preferred.
func StorageBaseDir() string {
	if env := os.Getenv("ALLOD_STORAGE_DIR"); env != "" {
		return env
	}
	if _, err := os.Stat("/mnt/allod-storage"); err == nil {
		return "/mnt/allod-storage"
	}
	return "%h/.local/share/allod/storage"
}

// ResolvedStorageBaseDir returns the actual filesystem path on disk for host operations,
// resolving systemd's %h specifier to the user's home directory.
func ResolvedStorageBaseDir() string {
	baseDir := StorageBaseDir()
	if strings.HasPrefix(baseDir, "%h") {
		if home, err := os.UserHomeDir(); err == nil {
			rel := strings.TrimPrefix(baseDir, "%h")
			rel = strings.TrimPrefix(rel, "/")
			rel = strings.TrimPrefix(rel, "\\")
			return filepath.Join(home, rel)
		}
	}
	return baseDir
}

// getMeshIP retrieves the IPv4 address of the WireGuard mesh interface (wt0).
// If an environment override (ALLOD_MESH_IP) is set, it is used.
// If wt0 is unavailable, it securely defaults to 127.0.0.1 (loopback) to prevent
// exposing mesh-scoped services to the local area network or the public Internet.
func getMeshIP() string {
	if env := os.Getenv("ALLOD_MESH_IP"); env != "" {
		return env
	}
	if ip := helper.GetInterfaceIPv4("wt0"); ip != "" {
		return ip
	}
	return "127.0.0.1"
}

// GenerateNetwork returns the Quadlet .network definition for inter-container communication.
func GenerateNetwork() string {
	return `[Network]
NetworkName=allod
`
}

// GenerateAIWorkspaceInternalNetwork returns the isolated internal Podman network for ai-workspace.
func GenerateAIWorkspaceInternalNetwork() string {
	return `[Network]
NetworkName=ai-workspace-internal
Internal=true
Driver=bridge
`
}

// EnsureAllodNetwork creates allod.network in the systemd quadlet directory if missing.
func EnsureAllodNetwork(outDir string) {
	_ = os.MkdirAll(outDir, 0755)
	_ = exec.Command("podman", "network", "create", "--ignore", "allod").Run()
	netFile := filepath.Join(outDir, "allod.network")
	if _, err := os.Stat(netFile); err != nil {
		_ = os.WriteFile(netFile, []byte(GenerateNetwork()), 0644)
	}
}

func generateContainer(unitName string, m *manifest.Manifest, img manifest.Image, level manifest.Level, isPrimary bool) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("# Generated by allod for unit: %s\n", unitName))
	sb.WriteString("[Unit]\n")
	sb.WriteString(fmt.Sprintf("Description=Allod Module: %s\n", unitName))
	sb.WriteString("After=network-online.target\n")
	if isPrimary && len(m.Images) > 1 {
		for i := 1; i < len(m.Images); i++ {
			shortName := imageShortName(m.Images[i].Ref)
			sb.WriteString(fmt.Sprintf("Requires=%s-%s.service\n", m.ID, shortName))
			sb.WriteString(fmt.Sprintf("After=%s-%s.service\n", m.ID, shortName))
		}
	}
	sb.WriteString("\n")

	sb.WriteString("[Container]\n")
	sb.WriteString(fmt.Sprintf("Image=%s:%s\n", img.Ref, img.Tag))
	sb.WriteString(fmt.Sprintf("ContainerName=%s\n", unitName))
	if strings.Contains(img.Ref, "cloudflared") || strings.Contains(img.Ref, "netbird") || m.ID == "network" {
		sb.WriteString("Network=host\n")
	} else if m.ID == "ai-workspace" {
		if isPrimary {
			sb.WriteString("Network=allod\n")
		}
		sb.WriteString("Network=ai-workspace-internal.network\n")
	} else {
		sb.WriteString("Network=allod\n")
	}
	execArgs := img.Args
	if m.ID == "search" && strings.Contains(img.Ref, "valkey") && len(execArgs) == 0 {
		execArgs = []string{"valkey-server", "/data/valkey.conf"}
	}
	if len(execArgs) > 0 {
		args := make([]string, len(execArgs))
		copy(args, execArgs)
		if m.ID == "backup" || strings.Contains(img.Ref, "rest-server") {
			if len(args) > 0 && strings.HasPrefix(args[0], "-") {
				args = append([]string{"/usr/bin/rest-server"}, args...)
			}
			hasPath := false
			for _, a := range args {
				if a == "--path" {
					hasPath = true
					break
				}
			}
			if !hasPath {
				args = append(args, "--path", "/data")
			}
		}
		sb.WriteString(fmt.Sprintf("Exec=%s\n", formatQuadletExecArgs(args)))
	}

	// Only publish host ports on the primary container of the module.
	// Secondary containers (databases, caches) communicate via Network=allod DNS.
	if isPrimary {
		for _, p := range m.Ports {
			cPort := p.N
			if p.ContainerPort > 0 {
				cPort = p.ContainerPort
			}
			if IsGatewayModule(m.ID) {
				// Web module: publish to loopback on internal port, TLS Gateway terminates external port
				internalPort := GetInternalPort(p.N)
				sb.WriteString(fmt.Sprintf("PublishPort=127.0.0.1:%d:%d\n", internalPort, cPort))
			} else if p.Scope == "localhost" || p.Scope == "loopback" {
				sb.WriteString(fmt.Sprintf("PublishPort=127.0.0.1:%d:%d\n", p.N, cPort))
			} else if p.Scope == "mesh" {
				meshIP := getMeshIP()
				sb.WriteString(fmt.Sprintf("PublishPort=%s:%d:%d\n", meshIP, p.N, cPort))
			} else {
				sb.WriteString(fmt.Sprintf("PublishPort=%d:%d\n", p.N, cPort))
			}
		}
	}

	// Persistent Storage Volumes
	baseDir := StorageBaseDir()
	switch m.ID {
	case "cloud":
		_ = ensureModuleSecret("cloud", "postgres", legacyCloudPostgresPassword)
		if isPrimary {
			sb.WriteString(fmt.Sprintf("Volume=%s/cloud/html:/var/www/html:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/cloud/data:/var/www/html/data:Z,U\n", baseDir))
			if strings.Contains(img.Ref, "nextcloud") {
				sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/cloud/secrets/postgres.env\n", baseDir))
			}
		} else if strings.Contains(img.Ref, "postgres") {
			sb.WriteString(fmt.Sprintf("Volume=%s/cloud/postgres:/var/lib/postgresql/data:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/cloud/secrets/postgres.env\n", baseDir))
		}
	case "photos":
		_ = ensureModuleSecret("photos", "postgres", legacyPhotosPostgresPassword)
		if isPrimary {
			sb.WriteString(fmt.Sprintf("Volume=%s/photos/upload:/usr/src/app/upload:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/photos/upload:/data:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/photos/secrets/postgres.env\n", baseDir))
		} else if strings.Contains(img.Ref, "postgres") {
			sb.WriteString(fmt.Sprintf("Volume=%s/photos/postgres:/var/lib/postgresql/data:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/photos/secrets/postgres.env\n", baseDir))
			sb.WriteString("ShmSize=128m\n")
		} else if strings.Contains(img.Ref, "valkey") {
			sb.WriteString(fmt.Sprintf("Volume=%s/photos/valkey:/data:Z,U\n", baseDir))
		}
	case "backup":
		sb.WriteString(fmt.Sprintf("Volume=%s/backup/vault:/data:Z,U\n", baseDir))
	case "media":
		sb.WriteString(fmt.Sprintf("Volume=%s/media/config:/config:Z,U\n", baseDir))
		sb.WriteString(fmt.Sprintf("Volume=%s/media/cache:/cache:Z,U\n", baseDir))
		sb.WriteString(fmt.Sprintf("Volume=%s/shares/public:/media:z,ro\n", baseDir))
		sb.WriteString(fmt.Sprintf("Volume=%s/shares/public:/shares/public:z,ro\n", baseDir))
		sb.WriteString(fmt.Sprintf("Volume=%s/shares:/shares:z,ro\n", baseDir))
	case "network":
		sb.WriteString(fmt.Sprintf("Volume=%s/network/netbird:/var/lib/netbird:Z\n", baseDir))
		sb.WriteString(fmt.Sprintf("Volume=%s/network/netbird:/etc/netbird:Z\n", baseDir))
		sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/network/secrets/netbird.env\n", baseDir))
	case "odysseus":
		_ = ensureOdysseusSecret()
		if isPrimary {
			sb.WriteString(fmt.Sprintf("Volume=%s/odysseus/data:/app/data:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/odysseus/logs:/app/logs:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/odysseus/models:/app/.cache/huggingface:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/odysseus/local:/app/.local:Z,U\n", baseDir))
			sb.WriteString("Environment=HF_HOME=/app/.cache/huggingface\n")
			sb.WriteString(fmt.Sprintf("Volume=%s/shares:/shares:z,ro\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/odysseus/secrets/odysseus.env\n", baseDir))
			sb.WriteString("ShmSize=512m\n")
		} else if strings.Contains(img.Ref, "chroma") {
			sb.WriteString(fmt.Sprintf("Volume=%s/odysseus/chroma:/chroma/chroma:Z,U\n", baseDir))
		}
	case "passwords":
		_ = ensurePasswordsSecret()
		sb.WriteString(fmt.Sprintf("Volume=%s/passwords/data:/data:Z,U\n", baseDir))
		sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/passwords/secrets/vaultwarden.env\n", baseDir))
	case "search":
		_ = ensureSearchConfig()
		if isPrimary {
			sb.WriteString(fmt.Sprintf("Volume=%s/search/config:/etc/searxng:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/search/secrets/searxng.env\n", baseDir))
		} else if strings.Contains(img.Ref, "valkey") {
			sb.WriteString(fmt.Sprintf("Volume=%s/search/valkey:/data:Z,U\n", baseDir))
		}
	case "ai-workspace":
		_ = ensureAIWorkspaceConfig()
		if isPrimary {
			sb.WriteString(fmt.Sprintf("Volume=%s/ai-workspace/data:/app/backend/data:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("EnvironmentFile=%s/ai-workspace/secrets/ai-workspace.env\n", baseDir))
		} else {
			sb.WriteString("# Optional local debug access to llama-swap /ui (uncomment + daemon-reload + restart):\n")
			sb.WriteString("# PublishPort=127.0.0.1:8090:8080\n")
			sb.WriteString(fmt.Sprintf("Volume=%s/ai-workspace/models:/models:Z,U\n", baseDir))
			sb.WriteString(fmt.Sprintf("Volume=%s/ai-workspace/config/config.yaml:/app/config.yaml:ro,Z\n", baseDir))
		}
	default:
		sb.WriteString(fmt.Sprintf("Volume=%s/%s:/data:Z,U\n", baseDir, m.ID))
	}

	if m.Privileges.Userns == "host" {
		sb.WriteString("UserNS=host\n")
	}
	for _, dev := range m.Privileges.Devices {
		if _, err := os.Stat(dev); err == nil || dev == "/dev/net/tun" || strings.HasPrefix(dev, "/dev/net/") {
			sb.WriteString(fmt.Sprintf("AddDevice=%s\n", dev))
		}
	}
	for _, cap := range m.Privileges.Caps {
		sb.WriteString(fmt.Sprintf("AddCapability=%s\n", cap))
	}

	sb.WriteString("\n[Service]\n")
	sb.WriteString("Restart=always\n")
	sb.WriteString("RestartSec=5s\n")
	sb.WriteString("TimeoutStartSec=900s\n")
	sb.WriteString("SuccessExitStatus=0 143 137\n")
	if m.ID == "ai-workspace" {
		if isPrimary {
			sb.WriteString("MemoryHigh=800M\n")
			sb.WriteString("MemoryMax=1.2G\n")
		} else {
			sb.WriteString("MemoryHigh=4.5G\n")
			sb.WriteString("MemoryMax=5.5G\n")
		}
	} else if level.RAMMB > 0 {
		sb.WriteString(fmt.Sprintf("MemoryMax=%dM\n", level.RAMMB))
	}

	sb.WriteString("\n[Install]\n")
	sb.WriteString("WantedBy=default.target\n")

	return sb.String()
}

func generateService(modID string, m *manifest.Manifest, level manifest.Level) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("# Generated by allod for native module: %s\n", modID))
	sb.WriteString("[Unit]\n")
	sb.WriteString(fmt.Sprintf("Description=Allod Native Module: %s\n", modID))
	sb.WriteString("After=network-online.target\n\n")

	sb.WriteString("[Service]\n")
	sb.WriteString("Type=oneshot\n")
	sb.WriteString("RemainAfterExit=yes\n")
	sb.WriteString("ExecStart=/bin/true\n")
	if level.RAMMB > 0 {
		sb.WriteString(fmt.Sprintf("MemoryMax=%dM\n", level.RAMMB))
	}

	sb.WriteString("\n[Install]\n")
	sb.WriteString("WantedBy=default.target\n")

	return sb.String()
}

// GetRunningContainers returns a set of container names currently running in rootless Podman.
func GetRunningContainers() map[string]bool {
	active := make(map[string]bool)
	out, err := exec.Command("podman", "ps", "--format", "{{.Names}}").Output()
	if err == nil {
		lines := strings.Split(string(out), "\n")
		for _, l := range lines {
			name := strings.TrimSpace(l)
			if name != "" {
				active[name] = true
			}
		}
	}
	return active
}

// IsModuleRunning checks if any container or systemd unit belonging to modID is actively running.
func IsModuleRunning(modID string, runningContainers map[string]bool) bool {
	if runningContainers == nil {
		runningContainers = GetRunningContainers()
	}
	for cName := range runningContainers {
		if cName == modID || strings.HasPrefix(cName, modID+"-") ||
			cName == "systemd-"+modID || strings.HasPrefix(cName, "systemd-"+modID+"-") {
			return true
		}
	}
	out, err := exec.Command("systemctl", "--user", "is-active", modID).Output()
	if err == nil && strings.TrimSpace(string(out)) == "active" {
		return true
	}
	return false
}

// StopAndRemoveContainers forcibly stops and terminates all systemd units and Podman containers
// associated with a module (including sub-containers like -postgres, -valkey, -headscale, etc.).
// If removeUnits is true, it also cleans up generated Quadlet .container and .service files.
func StopAndRemoveContainers(modID string, removeUnits bool) error {
	// 1. Gather all potential container names from active podman ps -a
	targets := make(map[string]bool)
	out, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").Output()
	if err == nil {
		lines := strings.Split(string(out), "\n")
		for _, line := range lines {
			name := strings.TrimSpace(line)
			if name == "" {
				continue
			}
			if name == modID || strings.HasPrefix(name, modID+"-") ||
				name == "systemd-"+modID || strings.HasPrefix(name, "systemd-"+modID+"-") {
				targets[name] = true
			}
		}
	}

	// Also always include well-known standard names
	standardNames := []string{
		modID,
		"systemd-" + modID,
		modID + "-postgres",
		"systemd-" + modID + "-postgres",
		modID + "-valkey",
		"systemd-" + modID + "-valkey",
		modID + "-netbird",
		"systemd-" + modID + "-netbird",
		modID + "-headscale",
		"systemd-" + modID + "-headscale",
		modID + "-cloudflared",
		"systemd-" + modID + "-cloudflared",
	}
	for _, sn := range standardNames {
		targets[sn] = true
	}

	// 2. Stop systemd units first
	for t := range targets {
		if !strings.HasPrefix(t, "systemd-") {
			_ = exec.Command("systemctl", "--user", "stop", t).Run()
		}
	}

	// 3. Forcibly stop and remove all matching Podman containers
	for t := range targets {
		_ = exec.Command("podman", "stop", "-t", "2", t).Run()
		_ = exec.Command("podman", "rm", "-f", t).Run()
	}

	// 4. Remove Quadlet and systemd unit files if requested
	home, _ := os.UserHomeDir()
	if removeUnits && home != "" {
		quadDir := filepath.Join(home, ".config", "containers", "systemd")
		systemdUserDir := filepath.Join(home, ".config", "systemd", "user")

		for _, dir := range []string{quadDir, systemdUserDir} {
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					name := e.Name()
					if strings.HasPrefix(name, modID+".") || strings.HasPrefix(name, modID+"-") {
						_ = os.Remove(filepath.Join(dir, name))
					}
				}
			}
		}
	}

	// 5. Remove stale CID files
	uid := os.Getuid()
	cidDir := fmt.Sprintf("/run/user/%d", uid)
	if entries, err := os.ReadDir(cidDir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), modID) && strings.HasSuffix(e.Name(), ".cid") {
				_ = os.Remove(filepath.Join(cidDir, e.Name()))
			}
		}
	}

	// 6. Reload systemd daemon & reset failed
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	_ = exec.Command("systemctl", "--user", "reset-failed").Run()

	return nil
}
