package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/asfaltobollente/allod/internal/backup"
	"github.com/asfaltobollente/allod/internal/config"
	"github.com/asfaltobollente/allod/internal/gateway"
	"github.com/asfaltobollente/allod/internal/helper"
	"github.com/asfaltobollente/allod/internal/manifest"
	"github.com/asfaltobollente/allod/internal/panel"
	"github.com/asfaltobollente/allod/internal/pki"
	"github.com/asfaltobollente/allod/internal/preflight"
	"github.com/asfaltobollente/allod/internal/quadlet"
	"github.com/asfaltobollente/allod/internal/ring"
	"github.com/asfaltobollente/allod/internal/state"
	"github.com/asfaltobollente/allod/internal/updater"
	"github.com/asfaltobollente/allod/internal/version"
	"github.com/asfaltobollente/allod/internal/watch"
	"github.com/asfaltobollente/allod/internal/wol"
)

//go:embed web/*
var webFS embed.FS

var validTriadUserRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,31}$`)
var reservedFamilyUsernames = map[string]bool{
	"root": true, "admin": true, "administrator": true,
	"allod": true, "allod-data": true, "allod-vault": true, "allod-watch": true,
	"daemon": true, "bin": true, "sys": true, "sync": true,
	"games": true, "man": true, "lp": true, "mail": true, "news": true,
	"uucp": true, "proxy": true, "www-data": true, "backup": true,
	"list": true, "irc": true, "nobody": true, "sshd": true, "systemd-network": true,
	"public": true, "photos": true, "media": true, "shares": true,
	"global": true, "homes": true, "printers": true, "netlogon": true, "sysvol": true,
}
var validVaultMeshHostRegex = regexp.MustCompile(`^(100\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|\[fd[0-9a-fA-F:]+\])(:[0-9]{1,5})?$`)
var validModuleTagRegex = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
var validNetBirdSetupKeyRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// requireValidModule rejects unknown or path-traversal module names with HTTP 400.
func requireValidModule(w http.ResponseWriter, mod string) bool {
	if !manifest.IsValidModule(mod) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo non valido o non consentito"})
		return false
	}
	return true
}

// requireValidModuleTag rejects non-empty image tags outside the allowed character set with HTTP 400.
func requireValidModuleTag(w http.ResponseWriter, tag string) bool {
	if tag != "" && !validModuleTagRegex.MatchString(tag) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Tag modulo non valido"})
		return false
	}
	return true
}
var globalBackupEngine = backup.NewEngine(dbPath, "config.yaml", "ring.yaml")

var (
	healthCacheMu      sync.Mutex
	healthCachePayload watch.NodeHealthPayload
	healthCacheAt      time.Time
)

func getCachedNodeHealthPayload() watch.NodeHealthPayload {
	healthCacheMu.Lock()
	defer healthCacheMu.Unlock()
	if !healthCacheAt.IsZero() && time.Since(healthCacheAt) < 30*time.Second {
		return healthCachePayload
	}
	healthCachePayload = buildNodeHealthPayload()
	healthCacheAt = time.Now()
	return healthCachePayload
}

func resolveWatchBinaryPath(arch string) string {
	if arch != "arm64" {
		arch = "amd64"
	}
	filename := fmt.Sprintf("allod-watch-linux-%s", arch)
	candidates := []string{
		filepath.Join("bin", filename),
		filepath.Join(".", "bin", filename),
		filepath.Join("/opt/allod/bin", filename),
	}
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		candidates = append(candidates,
			filepath.Join(exeDir, "bin", filename),
			filepath.Join(exeDir, filename),
		)
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func resolveWatchBinarySHA256(arch string) string {
	p := resolveWatchBinaryPath(arch)
	if p == "" {
		return ""
	}
	sum, err := computeFileSHA256(p)
	if err != nil {
		return ""
	}
	return sum
}

func getGitVersionBuildArgs() []string {
	cmd := exec.Command("git", "describe", "--tags", "--always", "--dirty")
	out, err := cmd.Output()
	if err == nil {
		v := strings.TrimSpace(string(out))
		if len(v) > 0 {
			return []string{"-ldflags", fmt.Sprintf("-X github.com/asfaltobollente/allod/internal/version.Version=%s", v)}
		}
	}
	return nil
}

func buildGoBinary(outputName, pkgPath string) ([]byte, error) {
	args := []string{"build"}
	args = append(args, getGitVersionBuildArgs()...)
	args = append(args, "-o", outputName, pkgPath)
	return exec.Command("go", args...).CombinedOutput()
}

type PanelResponse struct {
	Status  string      `json:"status"`
	Message string      `json:"message,omitempty"`
	Data    interface{} `json:"data,omitempty"`
}

type VolumeMountInfo struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	Exists        bool   `json:"exists"`
	SizeBytes     int64  `json:"size_bytes"`
	SizeHuman     string `json:"size_human"`
}

type ModuleInfo struct {
	ID            string             `json:"id"`
	Tier          string             `json:"tier"`
	CurrentLevel  string             `json:"current_level"`
	RuntimeStatus string             `json:"runtime_status"` // "running", "stopped", "failed", "off"
	Manifest      *manifest.Manifest `json:"manifest"`
	StoragePath   string             `json:"storage_path"`
	StorageSize   string             `json:"storage_size"`
	StorageBytes  int64              `json:"storage_bytes"`
	IsOnNASPool   bool               `json:"is_on_nas_pool"`
	Mounts        []VolumeMountInfo  `json:"mounts"`
}

func getConfigPath() string {
	if _, err := os.Stat("config.yaml"); err == nil {
		return "config.yaml"
	}
	return "configs/config.example.yaml"
}

func getModulesDir() string {
	candidates := []string{
		"modules",
		filepath.Join(".", "modules"),
		filepath.Join("..", "modules"),
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "allod", "modules"))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(exeDir, "modules"))
		candidates = append(candidates, filepath.Join(exeDir, "..", "modules"))
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.IsDir() {
			return c
		}
	}
	return "modules"
}

func getStorageRoot() string {
	storagePath := "/mnt/allod-storage"
	if _, err := os.Stat(storagePath); err != nil {
		storagePath = quadlet.ResolvedStorageBaseDir()
	}
	return storagePath
}

func getValidFamilyUsernames(st *state.Store) []string {
	if st == nil {
		return nil
	}
	members, err := st.ListFamilyMembers()
	if err != nil {
		return nil
	}
	var usernames []string
	for _, m := range members {
		u := strings.TrimSpace(m.Username)
		if u != "" && !strings.Contains(u, ".deleted") {
			usernames = append(usernames, u)
		}
	}
	return usernames
}

const dbPath = "state.db"

func getLocalNodeName(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Node.Name) != "" {
		return strings.TrimSpace(cfg.Node.Name)
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "allod-node"
}

func getLocalNodeAddress() string {
	if ip := getLocalNetBirdIP(); ip != "" {
		return ip
	}
	return "127.0.0.1 (Locale)"
}

func getLocalDatasets() []ring.Dataset {
	st, err := state.Open(dbPath)
	if err == nil {
		defer st.Close()
		selPathsJSON, _ := st.GetMeta("backup_selected_paths")
		if selPathsJSON != "" {
			var savedPaths []string
			if err := json.Unmarshal([]byte(selPathsJSON), &savedPaths); err == nil && len(savedPaths) > 0 {
				var dsList []ring.Dataset
				for _, p := range savedPaths {
					base := filepath.Base(p)
					sizeGB := int((ring.FastDirSize(p) + (1024*1024*1024 - 1)) / (1024 * 1024 * 1024))
					if sizeGB <= 0 {
						sizeGB = 1
					}
					dsList = append(dsList, ring.Dataset{
						ID:       base,
						SizeGB:   sizeGB,
						Critical: true,
					})
				}
				if len(dsList) > 0 {
					return dsList
				}
			}
		}
	}
	return []ring.Dataset{
		{ID: "photos", SizeGB: 40, Critical: true},
		{ID: "documents", SizeGB: 10, Critical: true},
	}
}

func getRingTopology(cfg *config.Config) (*ring.RingTopology, bool) {
	localID := getLocalNodeName(cfg)
	localAddr := getLocalNodeAddress()

	var topo *ring.RingTopology
	var loadedFromDisk bool

	if _, err := os.Stat("ring.yaml"); err == nil {
		if t, err := ring.LoadTopology("ring.yaml"); err == nil && t != nil {
			topo = t
			loadedFromDisk = true
		}
	}

	if topo == nil {
		topo = ring.NewRingTopology("allod-ring", 2)
	}

	if topo.Members == nil {
		topo.Members = make(map[string]*ring.Member)
	}

	needSave := false

	// Ensure the local primary node is ALWAYS present in the topology
	localMember, hasLocal := topo.Members[localID]
	if !hasLocal {
		// If there is an old generic "allod-node" member, rename it to localID
		if oldDefault, exists := topo.Members["allod-node"]; exists && localID != "allod-node" {
			delete(topo.Members, "allod-node")
			oldDefault.ID = localID
			if (oldDefault.Address == "127.0.0.1 (Locale)" || oldDefault.Address == "127.0.0.1") && localAddr != "127.0.0.1 (Locale)" {
				oldDefault.Address = localAddr
			}
			topo.Members[localID] = oldDefault
			localMember = oldDefault
			needSave = true
		} else {
			// Local node was missing (e.g. initial state or ring.yaml created with only remote vaults)
			localMember = &ring.Member{
				ID:       localID,
				Address:  localAddr,
				QuotaGB:  500,
				Datasets: getLocalDatasets(),
			}
			topo.AddMember(localMember)
			if loadedFromDisk {
				needSave = true
			}
		}
	} else {
		// Local node exists: if address was localhost but we now have a NetBird Mesh IP, update it
		if (localMember.Address == "127.0.0.1" || localMember.Address == "127.0.0.1 (Locale)") && localAddr != "127.0.0.1 (Locale)" {
			localMember.Address = localAddr
			if loadedFromDisk {
				needSave = true
			}
		}
		// If local node has 0 datasets, populate defaults/selected paths
		if len(localMember.Datasets) == 0 {
			localMember.Datasets = getLocalDatasets()
			if loadedFromDisk {
				needSave = true
			}
		}
	}

	if loadedFromDisk && needSave {
		_ = topo.Save("ring.yaml")
	}

	// Standalone if there is only 1 member (which is the local node itself)
	isStandalone := len(topo.Members) <= 1
	return topo, isStandalone
}

func getLocalNetBirdIP() string {
	if ip := helper.GetInterfaceIPv4("wt0"); ip != "" {
		return ip
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
					ipv4 := ipNet.IP.To4()
					if ipv4 != nil && ipv4[0] == 100 && (ipv4[1]&0xC0) == 64 {
						return ipv4.String()
					}
				}
			}
		}
	}
	return ""
}

func getLocalNetBirdIPv6() string {
	if ip := helper.GetInterfaceIPv6("wt0"); ip != "" {
		return ip
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
					if ipNet.IP.To4() == nil && !ipNet.IP.IsLinkLocalUnicast() {
						return ipNet.IP.String()
					}
				}
			}
		}
	}
	return ""
}

// getPrimaryMeshIP returns the canonical NetBird WireGuard Mesh IPv4/IPv6 address of this node.
// It checks the active wt0 interface, topology settings in ring.yaml, or falls back to standard 100.64.0.1.
func getPrimaryMeshIP() string {
	if ip := getLocalNetBirdIP(); ip != "" {
		return ip
	}
	// Check if local node address is stored in ring.yaml
	cfg, _ := config.LoadConfig(getConfigPath())
	localName := getLocalNodeName(cfg)
	if topo, _ := ring.LoadTopology("ring.yaml"); topo != nil && topo.Members != nil {
		if m, exists := topo.Members[localName]; exists && m != nil && strings.TrimSpace(m.Address) != "" {
			addr := strings.TrimSpace(m.Address)
			if strings.HasPrefix(addr, "100.") || strings.Contains(addr, ":") {
				host := addr
				if strings.Contains(host, ":") && !strings.HasSuffix(host, "]") {
					parts := strings.Split(host, ":")
					host = parts[0]
				}
				return host
			}
		}
	}
	if ip6 := getLocalNetBirdIPv6(); ip6 != "" {
		return ip6
	}
	return "100.64.0.1"
}

// buildPushEndpoint normalizes VPS host/IP and port into a valid HTTP/HTTPS heartbeat URL.
func buildPushEndpoint(rawHost string, port int) string {
	raw := strings.TrimSpace(rawHost)
	if raw == "" {
		return ""
	}
	if port <= 0 {
		port = 8443
	}

	scheme := "http"
	hasScheme := false
	if strings.HasPrefix(raw, "https://") {
		scheme = "https"
		hasScheme = true
		raw = strings.TrimPrefix(raw, "https://")
	} else if strings.HasPrefix(raw, "http://") {
		scheme = "http"
		hasScheme = true
		raw = strings.TrimPrefix(raw, "http://")
	}

	// Auto-correct common typo: *.alwaysdata.com -> *.alwaysdata.net (user sites are always on .net)
	if strings.HasSuffix(strings.ToLower(raw), ".alwaysdata.com") {
		raw = raw[:len(raw)-len(".alwaysdata.com")] + ".alwaysdata.net"
	}

	// Auto-upgrade to https if port is 443, 8443 or host contains alwaysdata.net and no explicit scheme was given
	if !hasScheme {
		if port == 443 || port == 8443 || strings.Contains(strings.ToLower(raw), "alwaysdata.net") {
			scheme = "https"
		}
	}

	raw = strings.TrimRight(raw, "/")

	if strings.Contains(raw, ":") && !strings.HasSuffix(raw, "]") {
		return fmt.Sprintf("%s://%s/api/heartbeat", scheme, raw)
	}

	if (scheme == "https" && port == 443) || (scheme == "http" && port == 80) {
		return fmt.Sprintf("%s://%s/api/heartbeat", scheme, raw)
	}

	return fmt.Sprintf("%s://%s:%d/api/heartbeat", scheme, raw, port)
}

func buildNodeHealthPayload() watch.NodeHealthPayload {
	nodeName := "allod-node"
	cfg, _ := config.LoadConfig(getConfigPath())
	if cfg != nil && cfg.Node.Name != "" {
		nodeName = cfg.Node.Name
	}

	vitals := preflight.GetServerVitals()
	ram := preflight.GetRealRAMStats()
	storageTopo := preflight.DetectStorageTopology()

	storagePath := "/mnt/allod-storage"
	if _, err := os.Stat(storagePath); err != nil {
		storagePath = quadlet.ResolvedStorageBaseDir()
	}
	totBytes, usedBytes, errUsage := preflight.GetDiskUsage(storagePath)

	storageOK := !storageTopo.HasWarning
	if !storageTopo.IsMounted && len(storageTopo.DataDisks) > 0 {
		storageOK = false
	}

	modeTag := ""
	if storageTopo.Mode == "raid1" {
		modeTag = " (RAID 1)"
	} else if storageTopo.Mode == "single" {
		modeTag = " (Single)"
	} else if storageTopo.Mode == "witness" {
		modeTag = " (Witness)"
	}

	storageStatus := "Integro e Sano" + modeTag
	if !storageOK {
		storageStatus = "⚠️ Attenzione" + modeTag
	}

	storageUsed := "N/D"
	storageFree := "N/D"
	freePct := 100

	if errUsage == nil && totBytes > 0 {
		freeBytes := totBytes - usedBytes
		if freeBytes < 0 {
			freeBytes = 0
		}
		freePct = int(float64(freeBytes) / float64(totBytes) * 100)
		storageUsed = formatBytes(usedBytes)
		storageFree = formatBytes(freeBytes)
	}

	var activeMods []string
	if cfg != nil {
		for name, m := range cfg.Modules {
			if m.Level != "off" && m.Level != "" {
				activeMods = append(activeMods, name)
			}
		}
	}

	smartOK := true
	var smartIssues []string
	var smartHealthyCount int

	client := helper.Client{SocketPath: "/run/allod/helper.sock"}
	for _, d := range storageTopo.DataDisks {
		if rep, err := client.SmartRead(d.Name); err == nil && rep != nil {
			if rep.SmartStatus == "FAILING" || (!rep.SmartPassed && rep.SmartStatus != "UNAVAILABLE" && rep.SmartStatus != "UNKNOWN") {
				smartOK = false
				smartIssues = append(smartIssues, fmt.Sprintf("%s (%s: GUASTO IMMINENTE)", d.Name, rep.ModelName))
			} else if rep.ReallocatedSectors > 50 {
				smartOK = false
				smartIssues = append(smartIssues, fmt.Sprintf("%s (%s: %d settori riallocati)", d.Name, rep.ModelName, rep.ReallocatedSectors))
			} else if rep.SmartStatus == "PASSED" {
				smartHealthyCount++
			}
		}
	}

	smartStatus := "Tutti i dischi integri (S.M.A.R.T. OK)"
	if !smartOK && len(smartIssues) > 0 {
		smartStatus = "🔴 Allarme Hardware S.M.A.R.T.: " + strings.Join(smartIssues, ", ")
		storageOK = false
		storageStatus = "⚠️ Rilevato Guasto S.M.A.R.T." + modeTag
	} else if len(storageTopo.DataDisks) == 0 {
		smartStatus = "Nessun disco dedicato rilevato"
	}

	return watch.NodeHealthPayload{
		Status:         "ok",
		NodeName:       nodeName,
		UptimeSeconds:  vitals.UptimeSeconds,
		StorageOK:      storageOK,
		StorageStatus:  storageStatus,
		StorageUsed:    storageUsed,
		StorageFree:    storageFree,
		StorageFreePct: freePct,
		CPULoad:        vitals.LoadAvg1,
		CPUTemp:        vitals.CPUTempC,
		MemoryUsedMB:   ram.UsedMB,
		MemoryTotalMB:  ram.TotalMB,
		ActiveModules:  activeMods,
		SmartOK:        smartOK,
		SmartStatus:    smartStatus,
	}
}

func getStorageInfo(modID string) (string, string, int64, bool, []VolumeMountInfo) {
	baseDir := "/mnt/allod-storage"
	isOnNAS := true
	if _, err := os.Stat(baseDir); err != nil {
		isOnNAS = false
		home, _ := os.UserHomeDir()
		baseDir = filepath.Join(home, ".local", "share", "allod", "storage")
	}

	modPath := filepath.Join(baseDir, modID)
	var mounts []VolumeMountInfo

	switch modID {
	case "cloud":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "html"), ContainerPath: "/var/www/html"},
			{HostPath: filepath.Join(modPath, "data"), ContainerPath: "/var/www/html/data"},
			{HostPath: filepath.Join(modPath, "postgres"), ContainerPath: "/var/lib/postgresql/data"},
		}
	case "photos":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "upload"), ContainerPath: "/usr/src/app/upload"},
			{HostPath: filepath.Join(modPath, "postgres"), ContainerPath: "/var/lib/postgresql/data"},
			{HostPath: filepath.Join(modPath, "valkey"), ContainerPath: "/data"},
		}
	case "backup":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "vault"), ContainerPath: "/data"},
		}
	case "shares":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "public"), ContainerPath: "/shares/public"},
		}
	case "media":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "data"), ContainerPath: "/media"},
			{HostPath: filepath.Join(modPath, "config"), ContainerPath: "/config"},
		}
	case "odysseus":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "data"), ContainerPath: "/app/data"},
			{HostPath: filepath.Join(modPath, "models"), ContainerPath: "/app/.cache/huggingface"},
			{HostPath: filepath.Join(modPath, "local"), ContainerPath: "/app/.local"},
			{HostPath: filepath.Join(modPath, "chroma"), ContainerPath: "/chroma/chroma"},
			{HostPath: filepath.Join(modPath, "secrets"), ContainerPath: "/secrets"},
			{HostPath: filepath.Join(modPath, "logs"), ContainerPath: "/app/logs"},
		}
	case "passwords":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "data"), ContainerPath: "/data"},
			{HostPath: filepath.Join(modPath, "secrets"), ContainerPath: "/secrets"},
		}
	case "search":
		mounts = []VolumeMountInfo{
			{HostPath: filepath.Join(modPath, "config"), ContainerPath: "/etc/searxng"},
			{HostPath: filepath.Join(modPath, "valkey"), ContainerPath: "/data (cache)"},
			{HostPath: filepath.Join(modPath, "secrets"), ContainerPath: "/secrets"},
		}
	default:
		mounts = []VolumeMountInfo{
			{HostPath: modPath, ContainerPath: "/data"},
		}
	}

	var totalBytes int64 = 0
	for i := range mounts {
		if fi, err := os.Stat(mounts[i].HostPath); err == nil {
			mounts[i].Exists = true
			if fi.IsDir() {
				s := dirSize(mounts[i].HostPath)
				mounts[i].SizeBytes = s
				mounts[i].SizeHuman = formatBytes(s)
				totalBytes += s
			}
		} else {
			mounts[i].Exists = false
			mounts[i].SizeHuman = "0 B"
		}
	}

	return modPath, formatBytes(totalBytes), totalBytes, isOnNAS, mounts
}

func dirSize(path string) int64 {
	var size int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size
}

func formatBytes(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%d B", b)
	}
	if b < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	}
	if b < 1024*1024*1024 {
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	}
	if b < 1024*1024*1024*1024 {
		return fmt.Sprintf("%.1f GB", float64(b)/(1024*1024*1024))
	}
	return fmt.Sprintf("%.2f TB", float64(b)/(1024*1024*1024*1024))
}

func getModuleRuntimeStatus(modName string, level string, runningContainers map[string]bool) string {
	if modName == "storage" {
		// Storage is active if /mnt/allod-storage is mounted or single/raid1 level is configured
		if _, err := os.Stat("/mnt/allod-storage"); err == nil {
			return "running"
		}
		if level == "off" || level == "" {
			return "off"
		}
		return "stopped"
	}
	if modName == "shares" {
		if out, err := exec.Command("systemctl", "is-active", "smbd").Output(); err == nil && strings.TrimSpace(string(out)) == "active" {
			return "running"
		}
		if level == "off" || level == "" {
			return "off"
		}
		return "stopped"
	}
	if modName == "network" {
		// 1. Check native systemd service first
		if out, err := exec.Command("systemctl", "is-active", "netbird").Output(); err == nil && strings.TrimSpace(string(out)) == "active" {
			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			if res, err := client.Execute("network.netbird_status", nil, false); err == nil && res.Ok {
				var stMap map[string]interface{}
				if err := json.Unmarshal([]byte(res.Output), &stMap); err == nil {
					if mgmt, ok := stMap["management"].(map[string]interface{}); ok {
						if conn, ok := mgmt["connected"].(bool); ok && !conn {
							return "stopped"
						}
					}
				}
			}
			return "running"
		}

		// 2. Check helper status (covers container or native when service active check differs)
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if res, err := client.Execute("network.netbird_status", nil, false); err == nil && res.Ok {
			var stMap map[string]interface{}
			if err := json.Unmarshal([]byte(res.Output), &stMap); err == nil {
				if mgmt, ok := stMap["management"].(map[string]interface{}); ok {
					if conn, ok := mgmt["connected"].(bool); ok && conn {
						return "running"
					}
				}
				if ip, ok := stMap["netbirdIp"].(string); ok && ip != "" {
					return "running"
				}
				if level == "off" || level == "" {
					return "off"
				}
				return "stopped"
			}
		}

		// 3. Check if running in a container
		if quadlet.IsModuleRunning("network", runningContainers) {
			return "running"
		}

		if level == "off" || level == "" {
			return "off"
		}
		return "stopped"
	}

	// Active rootless Podman containers check
	if quadlet.IsModuleRunning(modName, runningContainers) {
		return "running"
	}

	out, err := exec.Command("systemctl", "--user", "is-active", modName).Output()
	st := strings.TrimSpace(string(out))
	if err == nil && st == "active" {
		return "running"
	}
	if st == "failed" {
		return "failed"
	}
	if st == "activating" {
		return "starting"
	}
	if level == "off" || level == "" {
		return "off"
	}
	return "stopped"
}

func getTriadStatus() (allActive bool, sharesOk bool, photosOk bool, mediaOk bool, missing []string, reason string) {
	runningContainers := quadlet.GetRunningContainers()
	cfg, _ := config.LoadConfig(getConfigPath())

	lvlShares := "standard"
	lvlPhotos := "standard"
	lvlMedia := "basic"
	if cfg != nil && cfg.Modules != nil {
		if m, ok := cfg.Modules["shares"]; ok && m.Level != "" {
			lvlShares = m.Level
		}
		if m, ok := cfg.Modules["photos"]; ok && m.Level != "" {
			lvlPhotos = m.Level
		}
		if m, ok := cfg.Modules["media"]; ok && m.Level != "" {
			lvlMedia = m.Level
		}
	}

	stShares := getModuleRuntimeStatus("shares", lvlShares, runningContainers)
	stPhotos := getModuleRuntimeStatus("photos", lvlPhotos, runningContainers)
	stMedia := getModuleRuntimeStatus("media", lvlMedia, runningContainers)

	sharesOk = (stShares == "running")
	photosOk = (stPhotos == "running")
	mediaOk = (stMedia == "running")

	allActive = sharesOk && photosOk && mediaOk

	if !sharesOk {
		missing = append(missing, "Condivisione LAN (Samba)")
	}
	if !photosOk {
		missing = append(missing, "Foto & Backup (Immich)")
	}
	if !mediaOk {
		missing = append(missing, "Streaming Media (Jellyfin)")
	}

	if !allActive {
		reason = fmt.Sprintf("I seguenti servizi della Triade non sono attualmente attivi: %s. La Triade richiede che tutti e tre i servizi siano avviati per poter orchestrare automaticamente le cartelle personali, i permessi isolati e il bind-mount delle foto.", strings.Join(missing, ", "))
	}
	return
}

func linuxUserExists(username string) bool {
	if username == "" {
		return false
	}
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		idBin := "id"
		if p, errP := exec.LookPath("id"); errP == nil {
			idBin = p
		}
		return exec.Command(idBin, "-u", username).Run() == nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Split(line, ":")
		if len(parts) > 0 && parts[0] == username {
			return true
		}
	}
	return false
}

func ensureSystemUser(client *helper.Client, username string) error {
	if username == "" || !validTriadUserRegex.MatchString(username) {
		return fmt.Errorf("invalid username '%s'", username)
	}

	// 1. Quick check: does user already exist in Linux (/etc/passwd)?
	if linuxUserExists(username) {
		return nil
	}

	// 2. Authoritative creation via privileged root helper
	if client == nil {
		return fmt.Errorf("helper daemon is not connected")
	}

	if err := client.CreateUser(username); err != nil {
		return fmt.Errorf("failed to create Linux user '%s': %w", username, err)
	}

	if linuxUserExists(username) {
		return nil
	}
	return fmt.Errorf("user '%s' was not found in /etc/passwd after creation", username)
}

// regenerateActiveQuadlets re-generates all Quadlet unit files for configured active modules
// using the latest module manifests and optionally restarts active services.
func regenerateActiveQuadlets(report *strings.Builder, restartRunning bool) {
	home, _ := os.UserHomeDir()
	if home == "" {
		return
	}
	cfgPath := getConfigPath()
	cfg, _ := config.LoadConfig(cfgPath)
	modConfigs := make(map[string]string)
	if cfg != nil && cfg.Modules != nil {
		for mName, mCfg := range cfg.Modules {
			modConfigs[mName] = mCfg.Level
		}
	}
	if st, err := state.Open(dbPath); err == nil {
		if list, err := st.ListModules(); err == nil {
			for mName, sMod := range list {
				if _, exists := modConfigs[mName]; !exists || modConfigs[mName] == "" {
					modConfigs[mName] = sMod.Level
				}
			}
		}
		st.Close()
	}

	quadDir := filepath.Join(home, ".config", "containers", "systemd")
	systemdUserDir := filepath.Join(home, ".config", "systemd", "user")
	modDir := getModulesDir()
	_ = os.MkdirAll(quadDir, 0755)
	_ = os.MkdirAll(systemdUserDir, 0755)
	quadlet.EnsureAllodNetwork(quadDir)

	var toRestart []string
	for modName, curLevel := range modConfigs {
		if curLevel == "" || curLevel == "off" {
			continue
		}
		mPath := filepath.Join(modDir, modName, "module.yaml")
		m, err := manifest.LoadManifest(mPath)
		if err != nil {
			continue
		}
		genRes, err := quadlet.Generate(modName, m, curLevel)
		if err != nil {
			continue
		}
		for fname, content := range genRes.Files {
			if strings.HasSuffix(fname, ".service") {
				_ = os.WriteFile(filepath.Join(systemdUserDir, fname), []byte(content), 0644)
			}
			_ = os.WriteFile(filepath.Join(quadDir, fname), []byte(content), 0644)
		}
		if report != nil {
			report.WriteString(fmt.Sprintf("✓ Quadlet rigenerati per '%s' (livello: %s)\n", modName, curLevel))
		}

		if restartRunning && modName != "storage" && modName != "shares" && modName != "network" {
			out, _ := exec.Command("systemctl", "--user", "is-active", modName).Output()
			st := strings.TrimSpace(string(out))
			if st == "active" || st == "activating" || st == "reloading" {
				toRestart = append(toRestart, modName)
			}
		}
	}

	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	if restartRunning {
		for _, modName := range toRestart {
			if quadlet.IsGatewayModule(modName) {
				_ = exec.Command("podman", "rm", "-f", modName).Run()
			}
			_ = exec.Command("systemctl", "--user", "restart", modName).Run()
			if report != nil {
				report.WriteString(fmt.Sprintf("✓ Modulo '%s' riavviato (porte aggiornate: LAN + Mesh)\n", modName))
			}
		}
	}
}

// autoMigrateLegacyQuadlets ensures all active and existing Quadlet containers are migrated
// to use internal loopback ports behind the Sovereign TLS Gateway. If legacy host ports
// (8088, 8888, 2283, 8443, 8096, 7000) are found in Quadlet container files, they are updated,
// systemd daemon is reloaded, and any conflicting containers are restarted cleanly.
func autoMigrateLegacyQuadlets() {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}

	quadDir := filepath.Join(home, ".config", "containers", "systemd")
	if _, err := os.Stat(quadDir); os.IsNotExist(err) {
		return
	}

	legacyPortMap := map[string]struct {
		legacyPort   string
		internalPort string
	}{
		"passwords": {legacyPort: "8088:80", internalPort: "127.0.0.1:18088:80"},
		"search":    {legacyPort: "8888:8080", internalPort: "127.0.0.1:18888:8080"},
		"photos":    {legacyPort: "2283:2283", internalPort: "127.0.0.1:12283:2283"},
		"cloud":     {legacyPort: "8443:80", internalPort: "127.0.0.1:18443:80"},
		"media":     {legacyPort: "8096:8096", internalPort: "127.0.0.1:18096:8096"},
		"odysseus":  {legacyPort: "7000:7000", internalPort: "127.0.0.1:17000:7000"},
	}

	needsReload := false
	var modulesToRestart []string

	entries, err := os.ReadDir(quadDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".container") {
				continue
			}
			fPath := filepath.Join(quadDir, e.Name())
			data, errR := os.ReadFile(fPath)
			if errR != nil {
				continue
			}
			content := string(data)
			modBase := strings.TrimSuffix(e.Name(), ".container")
			if idx := strings.Index(modBase, "-"); idx != -1 {
				modBase = modBase[:idx]
			}

			mapping, isGatewayMod := legacyPortMap[modBase]
			if !isGatewayMod {
				continue
			}

			legacyPattern := fmt.Sprintf("PublishPort=%s", mapping.legacyPort)
			legacyZeroPattern := fmt.Sprintf("PublishPort=0.0.0.0:%s", mapping.legacyPort)
			targetInternal := fmt.Sprintf("PublishPort=%s", mapping.internalPort)

			if (strings.Contains(content, legacyPattern) || strings.Contains(content, legacyZeroPattern)) && !strings.Contains(content, targetInternal) {
				newContent := strings.ReplaceAll(content, legacyZeroPattern, targetInternal)
				newContent = strings.ReplaceAll(newContent, legacyPattern, targetInternal)
				if errW := os.WriteFile(fPath, []byte(newContent), 0644); errW == nil {
					fmt.Printf("[MIGRATION] ✓ Aggiornato Quadlet '%s': porta reindirizzata su %s\n", e.Name(), mapping.internalPort)
					needsReload = true
					modulesToRestart = append(modulesToRestart, modBase)
				}
			}
		}
	}

	// Always regenerate active modules using quadlet.Generate to ensure full consistency
	regenerateActiveQuadlets(nil, false)

	if needsReload || len(modulesToRestart) > 0 {
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		for _, m := range modulesToRestart {
			_ = exec.Command("systemctl", "--user", "stop", m).Run()
			_ = exec.Command("podman", "rm", "-f", m).Run()
			_ = exec.Command("systemctl", "--user", "start", m).Run()
			fmt.Printf("[MIGRATION] ✓ Modulo '%s' riavviato su porta interna loopback\n", m)
		}
	}
}

func main() {
	port := 8080
	cfgPath := getConfigPath()
	fmt.Printf("Avvio allod-panel (Web Dashboard Integrata) su porta %d (config: %s) ...\n", port, cfgPath)

	// Sovereign Family PKI & TLS Gateway initialization
	pkiStorageDir := filepath.Join(getStorageRoot(), "security", "pki")
	pkiMgr := pki.NewManager(pkiStorageDir)
	if err := pkiMgr.EnsureRootCA(); err != nil {
		fmt.Printf("[PKI] Avviso generazione Sovereign Family Root CA: %v\n", err)
	}
	if err := pkiMgr.EnsureServerCert(); err != nil {
		fmt.Printf("[PKI] Avviso generazione certificato server TLS: %v\n", err)
	}
	pkiMgr.StartAutoRenewal()

	// Migrazione automatica Quadlet legacy verso porte loopback TLS Gateway
	autoMigrateLegacyQuadlets()

	// Avvio Sovereign TLS Gateway per la terminazione crittografica dei moduli web
	gw := gateway.New(pkiMgr)
	if err := gw.Start(); err != nil {
		fmt.Printf("[GATEWAY] Avviso avvio TLS Gateway: %v\n", err)
	}
	defer gw.Stop()

	mux := http.NewServeMux()

	// 0. PKI Sovereign Family CA & Apple Profiles (Public access for family device onboarding)
	serveRootCA := func(w http.ResponseWriter, r *http.Request) {
		pemBytes, err := pkiMgr.GetRootCACertPEM()
		if err != nil {
			http.Error(w, "Errore caricamento certificato radice: "+err.Error(), http.StatusInternalServerError)
			return
		}
		filename := "Allod-Family-Root-CA.crt"
		contentType := "application/x-x509-ca-cert"
		if r.URL.Query().Get("format") == "cer" || strings.HasSuffix(r.URL.Path, ".cer") {
			filename = "Allod-Family-Root-CA.cer"
			contentType = "application/pkix-cert"
		} else if r.URL.Query().Get("format") == "pem" || strings.HasSuffix(r.URL.Path, ".pem") {
			filename = "Allod-Family-Root-CA.pem"
			contentType = "application/x-pem-file"
		} else if r.URL.Query().Get("format") == "txt" {
			filename = "Allod-Family-Root-CA.txt"
			contentType = "text/plain; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filename))
		w.Header().Set("Content-Length", strconv.Itoa(len(pemBytes)))
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pemBytes)
	}
	mux.HandleFunc("/api/pki/root.crt", serveRootCA)
	mux.HandleFunc("/api/pki/root.cer", serveRootCA)
	mux.HandleFunc("/api/pki/root.pem", serveRootCA)

	mux.HandleFunc("/api/pki/ios-profile", func(w http.ResponseWriter, r *http.Request) {
		profileBytes, err := pkiMgr.GenerateAppleMobileConfig()
		if err != nil {
			http.Error(w, "Errore generazione profilo Apple: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-apple-aspen-config")
		w.Header().Set("Content-Disposition", "attachment; filename=\"allod-family-security.mobileconfig\"")
		w.Header().Set("Content-Length", strconv.Itoa(len(profileBytes)))
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(profileBytes)
	})

	mux.HandleFunc("/api/pki/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status := pkiMgr.GetStatus()
		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   status,
		})
	})

	// 1. Static Web Assets from embed.FS
	subFS, err := fs.Sub(webFS, "web")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Errore caricamento asset embeddati: %v\n", err)
		os.Exit(1)
	}
	fileServer := http.FileServer(http.FS(subFS))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		fileServer.ServeHTTP(w, r)
	}))

	// Auth Handler & Routes
	authHandler := panel.NewAuthHandler(dbPath, &helper.Client{SocketPath: "/run/allod/helper.sock"})
	if stInit, errInit := state.Open(dbPath); errInit == nil {
		hasAdmin, _ := stInit.HasAdminAuth()
		if !hasAdmin {
			tokenBytes := make([]byte, 16)
			_, _ = rand.Read(tokenBytes)
			setupToken := hex.EncodeToString(tokenBytes)
			authHandler.SetupToken = setupToken
			fmt.Printf("[SECURITY] =================================================================\n")
			fmt.Printf("[SECURITY] PRIMO SETUP AMMINISTRATORE RICHIESTO\n")
			fmt.Printf("[SECURITY] Accedi da localhost (http://127.0.0.1:8080/setup) oppure usa il token:\n")
			fmt.Printf("[SECURITY] SETUP TOKEN: %s\n", setupToken)
			fmt.Printf("[SECURITY] =================================================================\n")
		}
		stInit.Close()
	}
	authHandler.EnsureSystemUser = func(client panel.HelperClient, username string) error {
		hc, ok := client.(*helper.Client)
		if !ok {
			return nil
		}
		return ensureSystemUser(hc, username)
	}
	authHandler.SetSambaPassword = func(client panel.HelperClient, username, password string) error {
		hc, ok := client.(*helper.Client)
		if !ok {
			return nil
		}
		return hc.SetSambaPassword(username, password)
	}
	authHandler.RegisterAuthRoutes(mux)

	// Login and Setup Routes
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		f, err := subFS.Open("login.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.Copy(w, f)
	})
	mux.HandleFunc("/setup", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
	})

	// Portal and Welcome Routes for Family Members
	mux.HandleFunc("/portal", func(w http.ResponseWriter, r *http.Request) {
		f, err := subFS.Open("portal.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.Copy(w, f)
	})
	mux.HandleFunc("/welcome", func(w http.ResponseWriter, r *http.Request) {
		target := "/portal"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})

	// 2. API Status
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cfg, err := config.LoadConfig(getConfigPath())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		realRAM := preflight.GetRealRAMStats()
		committed, _ := preflight.CommittedRAMInfo(cfg, "")

		helperConnected, helperPermDenied := checkHelperConnectivity()
		topo, isStandalone := getRingTopology(cfg)
		storageTopo := preflight.DetectStorageTopology()

		uid := os.Getuid()
		currentUser := os.Getenv("USER")
		if currentUser == "" {
			currentUser = fmt.Sprintf("uid-%d", uid)
		}
		isRootless := uid != 0

		data := map[string]interface{}{
			"version":                  version.Get(),
			"node_name":                getLocalNodeName(cfg),
			"channel":                  cfg.Node.Channel,
			"ram_total_mb":             realRAM.TotalMB,
			"ram_used_mb":              realRAM.UsedMB,
			"ram_available_mb":         realRAM.AvailableMB,
			"ram_free_mb":              realRAM.FreeMB,
			"core_reserved_mb":         preflight.CoreReservedMB,
			"ram_committed_mb":         committed,
			"helper_connected":         helperConnected,
			"helper_permission_denied": helperPermDenied,
			"group_repo":               cfg.Node.Group,
			"is_standalone":            isStandalone,
			"ring_members":             len(topo.Members),
			"is_rootless":              isRootless,
			"uid":                      uid,
			"current_user":             currentUser,
			"storage":                  storageTopo,
			"vitals":                   preflight.GetServerVitals(),
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: data})
	})

	// 2b. API System Vitals (lightweight live sensors query)
	mux.HandleFunc("/api/system/vitals", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		vitals := preflight.GetServerVitals()
		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: vitals})
	})

	// 2b-2. API System Metrics History (GET /api/system/history?range=1h|24h|7d|30d)
	mux.HandleFunc("/api/system/history", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rangeStr := r.URL.Query().Get("range")
		if rangeStr == "" {
			rangeStr = "24h"
		}

		st, err := state.Open(dbPath)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore DB: " + err.Error()})
			return
		}
		defer st.Close()

		points, err := st.GetMetricsHistory(rangeStr)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore lettura metriche: " + err.Error()})
			return
		}
		if points == nil {
			points = []state.SystemMetricRecord{}
		}

		resp := map[string]interface{}{
			"status": "ok",
			"data": map[string]interface{}{
				"range":  rangeStr,
				"points": points,
			},
		}
		json.NewEncoder(w).Encode(resp)
	})

	// 2b-3. API System Top Processes (GET /api/system/processes?limit=10&sort=cpu|mem)
	mux.HandleFunc("/api/system/processes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		limitStr := r.URL.Query().Get("limit")
		sortBy := r.URL.Query().Get("sort")
		limit := 10
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 50 {
			limit = l
		}
		if sortBy != "mem" {
			sortBy = "cpu"
		}
		procs, err := preflight.GetTopProcesses(limit, sortBy)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}
		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data: map[string]interface{}{
				"processes": procs,
				"sort_by":   sortBy,
				"count":     len(procs),
			},
		})
	})

	// 2c. API Health (sentinel prober endpoint for external watchdog)
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		authorized := false
		providedToken := strings.TrimSpace(r.Header.Get("X-Allod-Watch-Token"))
		if st, err := state.Open(dbPath); err == nil {
			if cfg, errCfg := st.GetSentinelConfig(); errCfg == nil && cfg != nil {
				expected := strings.TrimSpace(cfg.SecretToken)
				if expected != "" && subtle.ConstantTimeCompare([]byte(providedToken), []byte(expected)) == 1 {
					authorized = true
				}
			}
			if !authorized {
				if admToken := panel.GetSessionToken(r, panel.AdminCookieName); admToken != "" {
					if sess, errS := st.GetSession(admToken); errS == nil && sess != nil && sess.UserType == "admin" {
						authorized = true
					}
				}
			}
			st.Close()
		}
		if !authorized {
			_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
			return
		}
		payload := getCachedNodeHealthPayload()
		json.NewEncoder(w).Encode(payload)
	})

	// 2d. API Watch Config (GET /api/watch/config)
	mux.HandleFunc("/api/watch/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		st, err := state.Open(dbPath)
		if err != nil {
			http.Error(w, "DB error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer st.Close()

		cfg, err := st.GetSentinelConfig()
		if err != nil {
			http.Error(w, "Failed to load sentinel config: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if cfg == nil {
			cfg = &state.SentinelConfigRecord{
				Mode:                 "receiver",
				VPSPort:              8443,
				PushIntervalSeconds:  60,
				WeatherCity:          "Roma",
				DigestTime:           "08:30",
				DownThresholdSeconds: 300,
			}
		} else {
			if cfg.Mode == "" {
				cfg.Mode = "receiver"
			}
			if cfg.VPSPort <= 0 {
				cfg.VPSPort = 8443
			}
			if cfg.PushIntervalSeconds <= 0 {
				cfg.PushIntervalSeconds = 60
			}
			if cfg.DownThresholdSeconds <= 0 {
				if cfg.Mode == "receiver" || cfg.Mode == "push" {
					cfg.DownThresholdSeconds = 300
				} else {
					cfg.DownThresholdSeconds = 180
				}
			}
		}

		meshIP := getLocalNetBirdIP()

		resp := map[string]interface{}{
			"status": "ok",
			"data": map[string]interface{}{
				"config":  cfg,
				"mesh_ip": meshIP,
				"port":    8080,
			},
		}
		json.NewEncoder(w).Encode(resp)
	})

	// 2e. API Watch Save Config (POST /api/watch/config/save)
	mux.HandleFunc("/api/watch/config/save", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var input state.SentinelConfigRecord
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "JSON non valido: " + err.Error()})
			return
		}
		if err := validateSentinelConfig(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Configurazione non valida: " + err.Error()})
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore DB: " + err.Error()})
			return
		}
		defer st.Close()

		if err := st.SaveSentinelConfig(&input); err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Salvataggio fallito: " + err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Configurazione sentinella salvata con successo!"})
	})

	// 2f. API Watch Detect Chat ID (POST /api/watch/detect-chat-id)
	mux.HandleFunc("/api/watch/detect-chat-id", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Token string `json:"bot_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		token := strings.TrimSpace(req.Token)
		if token == "" {
			st, err := state.Open(dbPath)
			if err == nil {
				cfg, _ := st.GetSentinelConfig()
				st.Close()
				if cfg != nil {
					token = strings.TrimSpace(cfg.TelegramBotToken)
				}
			}
		}

		if token == "" {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Inserisci prima il Bot Token ricevuto da @BotFather."})
			return
		}

		chats, err := watch.GetChats(token)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore durante l'interrogazione dell'API Telegram: " + err.Error()})
			return
		}
		if len(chats) == 0 {
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "warn",
				Message: "Nessun messaggio recente trovato per questo bot.\n\nPer favore:\n1. Apri Telegram e cerca il tuo bot\n2. Clicca su 'AVVIA' (oppure invia il comando /start)\n3. Riprova a cliccare 'Rileva Chat ID'",
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Rilevate %d conversazioni attive con il bot!", len(chats)),
			Data:    chats,
		})
	})

	// 2g. API Watch Test Telegram (POST /api/watch/test-telegram)
	mux.HandleFunc("/api/watch/test-telegram", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Token  string `json:"bot_token"`
			ChatID string `json:"chat_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		token := strings.TrimSpace(req.Token)
		chatID := strings.TrimSpace(req.ChatID)

		if token == "" || chatID == "" {
			st, err := state.Open(dbPath)
			if err == nil {
				cfg, _ := st.GetSentinelConfig()
				st.Close()
				if cfg != nil {
					if token == "" {
						token = strings.TrimSpace(cfg.TelegramBotToken)
					}
					if chatID == "" {
						chatID = strings.TrimSpace(cfg.TelegramChatID)
					}
				}
			}
		}

		if token == "" || chatID == "" {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Token del bot e Chat ID sono entrambi necessari per inviare il messaggio di test."})
			return
		}

		client := watch.NewTelegramNotifier(token, chatID, 0)
		testMsg := fmt.Sprintf("🔔 <b>Allod Sentinel — Test Connessione</b>\n\n✅ Se ricevi questo messaggio, il bot Telegram è configurato correttamente ed è pronto a inviarti gli allarmi di blackout e i resoconti meteo!\n\n🕒 %s\n🏷️ Nodo: Allod Node", time.Now().Format("02/01/2006 15:04:05"))
		if err := client.Send(testMsg); err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invio fallito: " + err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Messaggio di prova inviato con successo! Controlla la chat Telegram."})
	})

	// 2g-2. API Watch Test Digest (POST /api/watch/test-digest)
	mux.HandleFunc("/api/watch/test-digest", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			City   string `json:"city"`
			Token  string `json:"bot_token"`
			ChatID string `json:"chat_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		city := strings.TrimSpace(req.City)
		token := strings.TrimSpace(req.Token)
		chatID := strings.TrimSpace(req.ChatID)

		st, err := state.Open(dbPath)
		if err == nil {
			cfg, _ := st.GetSentinelConfig()
			st.Close()
			if cfg != nil {
				if city == "" {
					city = strings.TrimSpace(cfg.WeatherCity)
				}
				if token == "" {
					token = strings.TrimSpace(cfg.TelegramBotToken)
				}
				if chatID == "" {
					chatID = strings.TrimSpace(cfg.TelegramChatID)
				}
			}
		}
		if city == "" {
			city = "Roma"
		}
		if token == "" || chatID == "" {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Token del bot e Chat ID sono entrambi necessari per inviare il resoconto di test."})
			return
		}

		weatherClient := watch.NewWeatherClient()
		wForecast, wErr := weatherClient.GetDailyForecast(city)
		var weatherStr string
		if wErr == nil {
			weatherStr = wForecast
		} else {
			weatherStr = fmt.Sprintf("🌤️ %s (Meteo temporaneamente non disponibile: %v)", city, wErr)
		}

		storagePath := "/mnt/allod-storage"
		if _, err := os.Stat(storagePath); err != nil {
			storagePath = quadlet.ResolvedStorageBaseDir()
		}
		totBytes, usedBytes, errUsage := preflight.GetDiskUsage(storagePath)
		storageUsed := "N/D"
		storageFree := "N/D"
		if errUsage == nil && totBytes > 0 {
			freeBytes := totBytes - usedBytes
			if freeBytes < 0 {
				freeBytes = 0
			}
			storageUsed = formatBytes(usedBytes)
			storageFree = formatBytes(freeBytes)
		}

		nodeName := "allod-node"
		if cfg, _ := config.LoadConfig(getConfigPath()); cfg != nil && cfg.Node.Name != "" {
			nodeName = cfg.Node.Name
		} else if h, errH := os.Hostname(); errH == nil && h != "" {
			nodeName = h
		}

		vitals := preflight.GetServerVitals()
		uptimeDur := time.Duration(vitals.UptimeSeconds) * time.Second
		if uptimeDur <= 0 {
			uptimeDur = 24 * time.Hour
		}

		ram := preflight.GetRealRAMStats()
		ramUsed := ram.UsedMB
		ramTotal := ram.TotalMB
		if ramTotal <= 0 {
			ramTotal = 8192
			ramUsed = 1024
		}

		storageStatus := "Integro e Sano"
		storageTopo := preflight.DetectStorageTopology()
		if storageTopo.ModeSummary != "" {
			storageStatus = fmt.Sprintf("Integro e Sano (%s)", storageTopo.ModeSummary)
		}

		client := watch.NewTelegramNotifier(token, chatID, 0)
		report := watch.DigestReport{
			NodeName:      nodeName,
			Uptime:        uptimeDur,
			StorageStatus: storageStatus,
			StorageUsed:   storageUsed,
			StorageFree:   storageFree,
			RAMUsedMB:     ramUsed,
			RAMTotalMB:    ramTotal,
			ActiveModules: []string{"shares", "storage", "watch", "media", "network", "photos"},
			WeatherInfo:   weatherStr,
		}
		if err := client.SendDailyDigest(report); err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invio fallito: " + err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Resoconto con meteo per '%s' inviato con successo su Telegram!", city),
			Data: map[string]interface{}{
				"weather": weatherStr,
			},
		})
	})

	// 2h. API Watch Installer Script (GET /api/watch/install.sh)
	mux.HandleFunc("/api/watch/install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")

		authorized := false
		st, err := state.Open(dbPath)
		var cfg *state.SentinelConfigRecord
		if err == nil {
			if admToken := panel.GetSessionToken(r, panel.AdminCookieName); admToken != "" {
				if sess, errGet := st.GetSession(admToken); errGet == nil && sess != nil && sess.UserType == "admin" {
					authorized = true
				}
			}
			cfg, _ = st.GetSentinelConfig()
			st.Close()
		}

		if !authorized {
			tokenParam := strings.TrimSpace(r.URL.Query().Get("t"))
			if tokenParam != "" && globalWatchInstallTokens.ValidateAndConsume(tokenParam) {
				authorized = true
			}
		}

		if !authorized {
			http.Error(w, "Accesso negato: richiesta autenticazione admin o token monouso valido (&t=...)", http.StatusForbidden)
			return
		}

		if cfg == nil {
			cfg = &state.SentinelConfigRecord{
				Mode:                 "receiver",
				VPSPort:              8443,
				PushIntervalSeconds:  60,
				WeatherCity:          "Roma",
				DigestTime:           "08:30",
				DownThresholdSeconds: 300,
			}
		}

		allodHost := strings.TrimSpace(r.Host)
		if allodHost != "" {
			if !isValidWatchHost(allodHost) {
				http.Error(w, "Header Host non valido", http.StatusBadRequest)
				return
			}
		} else {
			meshIP := getLocalNetBirdIP()
			if meshIP == "" {
				meshIP = "127.0.0.1"
			}
			allodHost = meshIP + ":8080"
			if !isValidWatchHost(allodHost) {
				http.Error(w, "Host locale non valido", http.StatusBadRequest)
				return
			}
		}

		if err := validateSentinelConfig(cfg); err != nil {
			http.Error(w, "Configurazione sentinella non valida: "+err.Error(), http.StatusBadRequest)
			return
		}

		nodeName := "allod-node"
		if c, _ := config.LoadConfig(getConfigPath()); c != nil && c.Node.Name != "" {
			nodeName = c.Node.Name
		}
		nodeName = sanitizeWatchNodeName(nodeName)

		tgEnabled := cfg.TelegramBotToken != "" && cfg.TelegramChatID != ""
		telegramTestBlock := buildWatchTelegramTestBlock(tgEnabled)
		shaAmd64 := resolveWatchBinarySHA256("amd64")
		shaArm64 := resolveWatchBinarySHA256("arm64")

		mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
		if mode == "" {
			if cfg.Mode != "" {
				mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
			} else {
				mode = "receiver"
			}
		}

		if mode == "receiver" || mode == "push" {
			vpsPort := cfg.VPSPort
			if vpsPort <= 0 {
				vpsPort = 8443
			}
			downThreshold := cfg.DownThresholdSeconds
			if downThreshold <= 0 {
				downThreshold = 300
			}

			script := fmt.Sprintf(`#!/usr/bin/env bash
# ==============================================================================
# Allod Watch Sentinel - Push Mode (Receiver) VPS Deploy
# ==============================================================================
set -e

echo ""
echo "=========================================================="
echo "🛡️  Installazione Allod Watch Sentinel su VPS (Push Mode)"
echo "=========================================================="
echo ""

if [ "$EUID" -ne 0 ]; then
  echo "❌ Errore: questo script deve essere eseguito come root."
  echo "   Rilancia con: curl -fsSL "http://%s/api/watch/install.sh?mode=push" | sudo bash"
  exit 1
fi

# 1. Rilevamento Architettura CPU
ARCH=$(uname -m)
case "$ARCH" in
  x86_64) GOARCH="amd64" ;;
  aarch64|arm64) GOARCH="arm64" ;;
  *)
    echo "❌ Architettura CPU $ARCH non supportata per l'installazione automatica."
    exit 1
    ;;
esac
echo "✓ Architettura CPU rilevata: $ARCH ($GOARCH)"

# 2. Download Binario e Verifica Checksum SHA-256
EXPECTED_SHA256=""
case "$GOARCH" in
  amd64) EXPECTED_SHA256="%s" ;;
  arm64) EXPECTED_SHA256="%s" ;;
esac
if [ -z "$EXPECTED_SHA256" ]; then
  echo "❌ Errore: checksum SHA-256 atteso non disponibile per allod-watch ($GOARCH)."
  exit 1
fi
TMP_BIN=$(mktemp /tmp/allod-watch.XXXXXX)
trap 'rm -f "$TMP_BIN"' EXIT
echo "⬇️  Scaricamento binario allod-watch..."
if ! curl -fsSL "https://raw.githubusercontent.com/asfaltobollente/allod/main/bin/allod-watch-linux-${GOARCH}" -o "$TMP_BIN"; then
  echo "⚠️ Download da GitHub non riuscito, provo dal nodo Allod..."
  curl -fsSL "http://%s/api/watch/binary?arch=${GOARCH}" -o "$TMP_BIN"
fi
echo "${EXPECTED_SHA256}  ${TMP_BIN}" | sha256sum -c -
install -o root -g root -m 0755 "$TMP_BIN" /usr/local/bin/allod-watch
rm -f "$TMP_BIN"
echo "✓ Binario verificato (SHA-256) e installato con successo in /usr/local/bin/allod-watch"

# 3. Utente di sistema dedicato e Configurazione
if ! getent group allod-watch >/dev/null 2>&1; then
  groupadd --system allod-watch 2>/dev/null || groupadd -r allod-watch
fi
if ! id -u allod-watch >/dev/null 2>&1; then
  NOLOGIN_SHELL="$(command -v nologin || echo /usr/sbin/nologin)"
  useradd --system --gid allod-watch --no-create-home --shell "$NOLOGIN_SHELL" allod-watch
fi
mkdir -p /etc/allod
chown root:allod-watch /etc/allod
chmod 0750 /etc/allod
cat << 'ALLOD_EOF' > /etc/allod/watch.yaml
mode: receiver

receiver:
  port: %d
  secret_token: "%s"

intervals:
  down_threshold_seconds: %d

telegram:
  enabled: %t
  bot_token: "%s"
  chat_id: "%s"

weather:
  enabled: true
  city: "%s"

digest:
  enabled: true
  time: "%s"
ALLOD_EOF

chown allod-watch:allod-watch /etc/allod/watch.yaml
chmod 600 /etc/allod/watch.yaml
echo "✓ Configurazione salvata in /etc/allod/watch.yaml"

# 4. Firewall UFW (se attivo)
if command -v ufw >/dev/null 2>&1; then
  if ufw status 2>/dev/null | grep -q "Status: active"; then
    echo "🔓 Apertura porta %d nel firewall UFW..."
    ufw allow %d/tcp || true
  fi
fi

# 5. Creazione Unit Systemd
cat << 'ALLOD_EOF' > /etc/systemd/system/allod-watch.service
[Unit]
Description=Allod Watch External Sentinel Daemon (Push Receiver)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=allod-watch
Group=allod-watch
ExecStart=/usr/local/bin/allod-watch run -c /etc/allod/watch.yaml
Restart=always
RestartSec=10
StandardOutput=journal
StandardError=journal
LimitNOFILE=65535
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true

[Install]
WantedBy=multi-user.target
ALLOD_EOF

# 6. Avvio e Abilitazione Servizio
systemctl daemon-reload
systemctl enable --now allod-watch.service

echo ""
echo "=========================================================="
echo "✅ Allod Watch Sentinel è ora in ascolto sulla porta %d!"
echo "   Stato servizio: systemctl status allod-watch"
echo "   Log in tempo reale: journalctl -u allod-watch -f"
echo "=========================================================="
echo ""

# 7. Notifica Telegram
%s`,
				allodHost,
				shaAmd64,
				shaArm64,
				allodHost,
				vpsPort,
				cfg.SecretToken,
				downThreshold,
				tgEnabled,
				cfg.TelegramBotToken,
				cfg.TelegramChatID,
				cfg.WeatherCity,
				cfg.DigestTime,
				vpsPort,
				vpsPort,
				vpsPort,
				telegramTestBlock,
			)
			w.Write([]byte(script))
			return
		}

		downThreshold := cfg.DownThresholdSeconds
		if downThreshold <= 0 {
			downThreshold = 180
		}

		script := fmt.Sprintf(`#!/usr/bin/env bash
# ==============================================================================
# Allod Watch Sentinel - Mesh Mode (Poller) VPS Deploy
# ==============================================================================
set -e

echo ""
echo "=========================================================="
echo "🛡️  Installazione e Avvio Allod Watch Sentinel su VPS (Mesh Mode)"
echo "=========================================================="
echo ""

if [ "$EUID" -ne 0 ]; then
  echo "❌ Errore: questo script deve essere eseguito come root."
  echo "   Rilancia con: curl -fsSL "http://%s/api/watch/install.sh?mode=mesh" | sudo bash"
  exit 1
fi

# 1. Rilevamento Architettura CPU
ARCH=$(uname -m)
case "$ARCH" in
  x86_64) GOARCH="amd64" ;;
  aarch64|arm64) GOARCH="arm64" ;;
  *)
    echo "❌ Architettura CPU $ARCH non supportata per l'installazione automatica."
    exit 1
    ;;
esac
echo "✓ Architettura CPU rilevata: $ARCH ($GOARCH)"

# 2. Download Binario dal nodo Allod e Verifica Checksum SHA-256
EXPECTED_SHA256=""
case "$GOARCH" in
  amd64) EXPECTED_SHA256="%s" ;;
  arm64) EXPECTED_SHA256="%s" ;;
esac
if [ -z "$EXPECTED_SHA256" ]; then
  echo "❌ Errore: checksum SHA-256 atteso non disponibile per allod-watch ($GOARCH)."
  exit 1
fi
TMP_BIN=$(mktemp /tmp/allod-watch.XXXXXX)
trap 'rm -f "$TMP_BIN"' EXIT
echo "⬇️  Scaricamento binario allod-watch da http://%s..."
if ! curl -fsSL "http://%s/api/watch/binary?arch=${GOARCH}" -o "$TMP_BIN"; then
  echo "⚠️ Download dal nodo Allod non riuscito, provo da GitHub..."
  curl -fsSL "https://raw.githubusercontent.com/asfaltobollente/allod/main/bin/allod-watch-linux-${GOARCH}" -o "$TMP_BIN"
fi
echo "${EXPECTED_SHA256}  ${TMP_BIN}" | sha256sum -c -
install -o root -g root -m 0755 "$TMP_BIN" /usr/local/bin/allod-watch
rm -f "$TMP_BIN"
echo "✓ Binario verificato (SHA-256) e installato con successo in /usr/local/bin/allod-watch"

# 3. Utente di sistema dedicato e Configurazione
if ! getent group allod-watch >/dev/null 2>&1; then
  groupadd --system allod-watch 2>/dev/null || groupadd -r allod-watch
fi
if ! id -u allod-watch >/dev/null 2>&1; then
  NOLOGIN_SHELL="$(command -v nologin || echo /usr/sbin/nologin)"
  useradd --system --gid allod-watch --no-create-home --shell "$NOLOGIN_SHELL" allod-watch
fi
mkdir -p /etc/allod
chown root:allod-watch /etc/allod
chmod 0750 /etc/allod
cat << 'ALLOD_EOF' > /etc/allod/watch.yaml
mode: poller

server:
  port: 9099

nodes:
  - name: "%s"
    url: "http://%s/api/health"
    interval_seconds: 30
    down_threshold_seconds: %d

telegram:
  enabled: %t
  bot_token: "%s"
  chat_id: "%s"

weather:
  enabled: true
  city: "%s"

digest:
  enabled: true
  time: "%s"
ALLOD_EOF

chown allod-watch:allod-watch /etc/allod/watch.yaml
chmod 600 /etc/allod/watch.yaml
echo "✓ Configurazione salvata in /etc/allod/watch.yaml"

# 4. Creazione Unit Systemd
cat << 'ALLOD_EOF' > /etc/systemd/system/allod-watch.service
[Unit]
Description=Allod Watch External Sentinel Daemon (Mesh Poller)
After=network-online.target netbird.service
Wants=network-online.target

[Service]
Type=simple
User=allod-watch
Group=allod-watch
ExecStart=/usr/local/bin/allod-watch run -c /etc/allod/watch.yaml
Restart=always
RestartSec=10
StandardOutput=journal
StandardError=journal
LimitNOFILE=65535
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true

[Install]
WantedBy=multi-user.target
ALLOD_EOF

# 5. Avvio e Abilitazione Servizio
systemctl daemon-reload
systemctl enable --now allod-watch.service

echo ""
echo "=========================================================="
echo "✅ Allod Watch Sentinel è ora ATTIVO e in esecuzione!"
echo "   Stato servizio: systemctl status allod-watch"
echo "   Log in tempo reale: journalctl -u allod-watch -f"
echo "=========================================================="
echo ""

# 6. Notifica Telegram
%s`,
			allodHost,
			shaAmd64,
			shaArm64,
			allodHost,
			allodHost,
			nodeName,
			allodHost,
			downThreshold,
			tgEnabled,
			cfg.TelegramBotToken,
			cfg.TelegramChatID,
			cfg.WeatherCity,
			cfg.DigestTime,
			telegramTestBlock,
		)

		w.Write([]byte(script))
	})

	// 2i. API Watch Binary (GET /api/watch/binary?arch=amd64|arm64)
	mux.HandleFunc("/api/watch/binary", func(w http.ResponseWriter, r *http.Request) {
		arch := r.URL.Query().Get("arch")
		if arch != "arm64" {
			arch = "amd64"
		}

		candidates := []string{
			filepath.Join("bin", fmt.Sprintf("allod-watch-linux-%s", arch)),
			filepath.Join(".", "bin", fmt.Sprintf("allod-watch-linux-%s", arch)),
			filepath.Join("/usr/local/bin", "allod-watch"),
		}

		var targetPath string
		for _, c := range candidates {
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				targetPath = c
				break
			}
		}

		if targetPath == "" {
			http.Error(w, fmt.Sprintf("Binario allod-watch per architettura %s non disponibile", arch), http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename=allod-watch")
		http.ServeFile(w, r, targetPath)
	})

	// 2i-2. API Watch Generate Install Token (POST /api/watch/install-token)
	mux.HandleFunc("/api/watch/install-token", HandleWatchInstallToken)

	// 2j. API Watch Generate Secret Token (POST /api/watch/generate-token)
	mux.HandleFunc("/api/watch/generate-token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore generazione token: " + err.Error()})
			return
		}
		token := hex.EncodeToString(b)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok",
			"token":  token,
		})
	})

	// 2k. API Watch Test Push (POST /api/watch/test-push)
	mux.HandleFunc("/api/watch/test-push", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			VPSHost     string `json:"vps_host"`
			VPSPort     int    `json:"vps_port"`
			SecretToken string `json:"secret_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		host := strings.TrimSpace(req.VPSHost)
		port := req.VPSPort
		token := strings.TrimSpace(req.SecretToken)

		if host == "" {
			st, err := state.Open(dbPath)
			if err == nil {
				cfg, _ := st.GetSentinelConfig()
				st.Close()
				if cfg != nil {
					host = strings.TrimSpace(cfg.VPSHost)
					if port <= 0 {
						port = cfg.VPSPort
					}
					if token == "" {
						token = strings.TrimSpace(cfg.SecretToken)
					}
				}
			}
		}

		if host == "" {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Host o indirizzo IP del VPS non configurato."})
			return
		}
		if port <= 0 {
			port = 8443
		}

		endpoint := buildPushEndpoint(host, port)

		payload := buildNodeHealthPayload()
		data, err := json.Marshal(payload)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore serializzazione payload: " + err.Error()})
			return
		}

		httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore creazione richiesta HTTP: " + err.Error()})
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if token != "" {
			httpReq.Header.Set("X-Allod-Token", token)
		}

		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(httpReq)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Impossibile raggiungere il VPS (%s): %v. Assicurati di aver prima eseguito il comando del Passo 2 sulla tua VPS e che la porta %d sia aperta nel firewall.", endpoint, err, port),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Il VPS ha risposto 401 Unauthorized: il Token Segreto non corrisponde a quello impostato sulla Sentinella.",
			})
			return
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Il VPS ha risposto con codice HTTP imprevisto: %d", resp.StatusCode),
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Heartbeat push inviato e confermato con successo dal VPS (HTTP %d)!", resp.StatusCode),
		})
	})

	// 2l. API Wake-on-LAN Devices (GET/POST/DELETE /api/wol/devices)
	mux.HandleFunc("/api/wol/devices", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		st, err := state.Open(dbPath)
		if err != nil {
			http.Error(w, "DB error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer st.Close()

		switch r.Method {
		case http.MethodGet:
			devs, err := st.ListWoLDevices()
			if err != nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore caricamento dispositivi: " + err.Error()})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: devs})

		case http.MethodPost:
			var dev state.WoLDevice
			if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Dati non validi: " + err.Error()})
				return
			}
			hw, err := wol.ParseMAC(dev.MACAddress)
			if err != nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Indirizzo MAC non valido: " + err.Error()})
				return
			}
			dev.MACAddress = hw.String()
			if strings.TrimSpace(dev.Name) == "" {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Inserisci un nome per il dispositivo."})
				return
			}

			if err := st.SaveWoLDevice(&dev); err != nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Salvataggio fallito: " + err.Error()})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Dispositivo salvato con successo!", Data: dev})

		case http.MethodDelete:
			idStr := r.URL.Query().Get("id")
			id, _ := strconv.ParseInt(idStr, 10, 64)
			if id <= 0 {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "ID dispositivo mancante o non valido."})
				return
			}
			if err := st.DeleteWoLDevice(id); err != nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Cancellazione fallita: " + err.Error()})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Dispositivo eliminato con successo."})

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// 2k. API Wake-on-LAN Wake Trigger (POST /api/wol/wake)
	mux.HandleFunc("/api/wol/wake", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			ID          int64  `json:"id"`
			MACAddress  string `json:"mac_address"`
			BroadcastIP string `json:"broadcast_ip"`
			Port        int    `json:"port"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		targetMAC := strings.TrimSpace(req.MACAddress)
		bcast := strings.TrimSpace(req.BroadcastIP)
		port := req.Port
		var devName string

		st, err := state.Open(dbPath)
		if err == nil {
			defer st.Close()
			if req.ID > 0 {
				dev, errD := st.GetWoLDevice(req.ID)
				if errD == nil && dev != nil {
					targetMAC = dev.MACAddress
					devName = dev.Name
					if bcast == "" {
						bcast = dev.BroadcastIP
					}
					if port <= 0 {
						port = dev.Port
					}
				}
			}
		}

		if targetMAC == "" {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Indirizzo MAC o ID dispositivo obbligatorio."})
			return
		}

		res, err := wol.Send(targetMAC, bcast, port)
		if err != nil {
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invio Magic Packet fallito: " + err.Error()})
			return
		}

		if st != nil && req.ID > 0 {
			_ = st.RecordWoLWake(req.ID)
		}

		displayName := targetMAC
		if devName != "" {
			displayName = fmt.Sprintf("%s (%s)", devName, targetMAC)
		}
		msg := fmt.Sprintf("Magic Packet inviato con successo a %s!", displayName)
		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: msg, Data: res})
	})

	// 3. API Modules list
	mux.HandleFunc("/api/modules", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cfg, err := config.LoadConfig(getConfigPath())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		modDir := getModulesDir()
		entries, err := os.ReadDir(modDir)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		runningContainers := quadlet.GetRunningContainers()
		var modules []ModuleInfo
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			modName := e.Name()
			mPath := filepath.Join(modDir, modName, "module.yaml")
			m, err := manifest.LoadManifest(mPath)
			if err != nil {
				continue
			}

			curLevel := "off"
			if modCfg, exists := cfg.Modules[modName]; exists && modCfg.Level != "" {
				curLevel = modCfg.Level
			}

			runtimeStatus := getModuleRuntimeStatus(modName, curLevel, runningContainers)
			sPath, sSize, sBytes, isNAS, mounts := getStorageInfo(modName)

			modules = append(modules, ModuleInfo{
				ID:            modName,
				Tier:          m.Tier,
				CurrentLevel:  curLevel,
				RuntimeStatus: runtimeStatus,
				Manifest:      m,
				StoragePath:   sPath,
				StorageSize:   sSize,
				StorageBytes:  sBytes,
				IsOnNASPool:   isNAS,
				Mounts:        mounts,
			})
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: modules})
	})

	// 4. API Modules Start
	mux.HandleFunc("/api/modules/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module string `json:"module"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Module == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invalid JSON"})
			return
		}
		if !requireValidModule(w, req.Module) {
			return
		}

		// Auto-generate Quadlets if missing or needed
		cfgPath := getConfigPath()
		cfg, _ := config.LoadConfig(cfgPath)
		level := "standard"
		if cfg != nil && cfg.Modules != nil {
			if mcfg, ok := cfg.Modules[req.Module]; ok && mcfg.Level != "" && mcfg.Level != "off" {
				level = mcfg.Level
			}
		}

		modDir := getModulesDir()
		mPath := filepath.Join(modDir, req.Module, "module.yaml")
		m, err := manifest.LoadManifest(mPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Manifest non trovato per '%s' in %s: %v", req.Module, mPath, err)})
			return
		}
		if m.ID != req.Module {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo non valido o non consentito"})
			return
		}

		if _, ok := m.Levels[level]; !ok {
			if _, ok := m.Levels["hybrid"]; ok {
				level = "hybrid"
			} else if _, ok := m.Levels["basic"]; ok {
				level = "basic"
			} else if _, ok := m.Levels["standard"]; ok {
				level = "standard"
			} else {
				for k := range m.Levels {
					if k != "off" {
						level = k
						break
					}
				}
			}
		}

		// Ensure module storage directories and permissions are prepared via helper (root)
		hClient := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if res, err := hClient.Execute("storage.prepare_module", map[string]interface{}{"module": req.Module}, false); err != nil || !res.Ok {
			hClient.SocketPath = "allod-helper.sock"
			if res, err = hClient.Execute("storage.prepare_module", map[string]interface{}{"module": req.Module}, false); err != nil || !res.Ok {
				hClient.SocketPath = "/run/allod/helper.sock"
				if res, err = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false); err != nil || !res.Ok {
					hClient.SocketPath = "allod-helper.sock"
					_, _ = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false)
				}
			}
		}

		genRes, err := quadlet.Generate(req.Module, m, level)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Errore generazione Quadlet per %s: %v", req.Module, err)})
			return
		}

		home, _ := os.UserHomeDir()
		if home != "" {
			quadDir := filepath.Join(home, ".config", "containers", "systemd")
			systemdUserDir := filepath.Join(home, ".config", "systemd", "user")
			_ = os.MkdirAll(quadDir, 0755)
			_ = os.MkdirAll(systemdUserDir, 0755)
			quadlet.EnsureAllodNetwork(quadDir)
			for fname, content := range genRes.Files {
				if strings.HasSuffix(fname, ".service") {
					_ = os.WriteFile(filepath.Join(systemdUserDir, fname), []byte(content), 0644)
				}
				if err := os.WriteFile(filepath.Join(quadDir, fname), []byte(content), 0644); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Errore scrittura file %s: %v", fname, err)})
					return
				}
			}
		}

		if req.Module == "shares" {
			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			res, err := client.Execute("shares.apply", map[string]interface{}{
				"name": "shares",
				"path": "/mnt/allod-storage/shares",
			}, false)
			if err != nil {
				client.SocketPath = "allod-helper.sock"
				res, err = client.Execute("shares.apply", map[string]interface{}{
					"name": "shares",
					"path": "/mnt/allod-storage/shares",
				}, false)
			}
			if err != nil || !res.Ok {
				w.WriteHeader(http.StatusInternalServerError)
				errMsg := "Errore comunicazione helper Samba (allod-helperd è avviato con sudo?)"
				if err != nil {
					errMsg = err.Error()
				} else if res.Error != "" {
					errMsg = res.Error
				}
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: errMsg})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Condivisione Samba avviata con successo su /mnt/allod-storage/shares"})
			return
		}

		if req.Module == "network" {
			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			res, err := client.Execute("network.netbird_up", nil, false)
			if err != nil {
				client.SocketPath = "allod-helper.sock"
				res, err = client.Execute("network.netbird_up", nil, false)
			}
			if err != nil || !res.Ok {
				w.WriteHeader(http.StatusInternalServerError)
				errMsg := "Errore comunicazione helper NetBird (verifica che allod-helperd sia in esecuzione come root)"
				if err != nil {
					errMsg = err.Error()
				} else if res.Error != "" {
					errMsg = res.Error
				}
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: errMsg})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Modulo network (NetBird) avviato con successo tramite allod-helperd"})
			return
		}

		quadlet.EnsureStorageDirectories(req.Module)

		reloadOut, _ := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput()
		_ = exec.Command("systemctl", "--user", "reset-failed").Run()

		// Start secondary containers first if any
		_ = exec.Command("systemctl", "--user", "start", req.Module+"-postgres").Run()
		_ = exec.Command("systemctl", "--user", "start", req.Module+"-valkey").Run()

		startOut, err := exec.Command("systemctl", "--user", "start", req.Module).CombinedOutput()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			errMsg := strings.TrimSpace(string(startOut))
			if errMsg == "" {
				errMsg = strings.TrimSpace(string(reloadOut))
			}
			if errMsg == "" {
				errMsg = err.Error()
			}

			// Capture actual failure reason from journalctl or podman logs
			var detailMsg string
			if jOut, jErr := exec.Command("journalctl", "--user", "-u", req.Module, "-n", "12", "--no-pager").CombinedOutput(); jErr == nil && len(jOut) > 0 {
				detailMsg = strings.TrimSpace(string(jOut))
			}
			if detailMsg == "" {
				if pOut, pErr := exec.Command("podman", "logs", "--tail", "12", req.Module).CombinedOutput(); pErr == nil && len(pOut) > 0 {
					detailMsg = strings.TrimSpace(string(pOut))
				}
			}
			if detailMsg != "" {
				errMsg = fmt.Sprintf("%s\n\n[Diagnostica automatica]:\n%s", errMsg, detailMsg)
			}

			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Errore avvio servizio %s: %s", req.Module, errMsg)})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: fmt.Sprintf("Avvio del modulo %s avviato con successo", req.Module)})
	})

	// 5. API Modules Stop
	mux.HandleFunc("/api/modules/stop", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module string `json:"module"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Module == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invalid JSON"})
			return
		}
		if !requireValidModule(w, req.Module) {
			return
		}

		if req.Module == "shares" {
			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			res, err := client.Execute("shares.apply", map[string]interface{}{
				"name":    "shares",
				"path":    "/mnt/allod-storage/shares",
				"enabled": false,
			}, false)
			if err != nil {
				client.SocketPath = "allod-helper.sock"
				res, err = client.Execute("shares.apply", map[string]interface{}{
					"name":    "shares",
					"path":    "/mnt/allod-storage/shares",
					"enabled": false,
				}, false)
			}
			if err != nil || !res.Ok {
				_ = exec.Command("systemctl", "stop", "smbd").Run()
			}
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Condivisione Samba fermata con successo"})
			return
		}

		if req.Module == "network" {
			go func() {
				time.Sleep(150 * time.Millisecond)
				client := helper.Client{SocketPath: "/run/allod/helper.sock"}
				_, err := client.Execute("network.netbird_down", nil, false)
				if err != nil {
					client.SocketPath = "allod-helper.sock"
					_, _ = client.Execute("network.netbird_down", nil, false)
				}
				_ = exec.Command("systemctl", "--user", "stop", "network").Run()
				_ = exec.Command("podman", "rm", "-f", "network").Run()
				_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()
			}()
			json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: "Modulo network (NetBird) fermato con successo"})
			return
		}

		_ = quadlet.StopAndRemoveContainers(req.Module, false)
		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: fmt.Sprintf("Modulo %s fermato e container rimossi con successo", req.Module)})
	})

	// 5a. API System Sweep (Podman ghost containers & dangling images sweeper)
	mux.HandleFunc("/api/system/sweep", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		// 1. Prune dead / exited user containers
		cntPruneOut, _ := exec.Command("podman", "container", "prune", "-f").CombinedOutput()

		// 2. Prune dangling unused user images
		imgPruneOut, _ := exec.Command("podman", "image", "prune", "-f").CombinedOutput()

		// 3. Prune root containers and dangling images via privileged helper
		rootCntPruned := ""
		rootImgPruned := ""
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if resp, err := client.Execute("containers.prune", nil, false); err == nil && resp.Ok && resp.Output != "" {
			var rootRes map[string]string
			if err := json.Unmarshal([]byte(resp.Output), &rootRes); err == nil {
				rootCntPruned = rootRes["containers_pruned"]
				rootImgPruned = rootRes["images_pruned"]
			}
		}

		// 4. Remove stale .cid files
		uid := os.Getuid()
		cidDir := fmt.Sprintf("/run/user/%d", uid)
		var cleanedCids []string
		if entries, err := os.ReadDir(cidDir); err == nil {
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".cid") {
					cidPath := filepath.Join(cidDir, entry.Name())
					_ = os.Remove(cidPath)
					cleanedCids = append(cleanedCids, entry.Name())
				}
			}
		}

		// 5. Terminate any orphan containers for modules configured as 'off'
		var orphansCleaned []string
		cfg, _ := config.LoadConfig(getConfigPath())
		if cfg != nil {
			for modID, modCfg := range cfg.Modules {
				if modCfg.Level == "off" || modCfg.Level == "" {
					if quadlet.IsModuleRunning(modID, nil) {
						_ = quadlet.StopAndRemoveContainers(modID, true)
						orphansCleaned = append(orphansCleaned, modID)
					}
				}
			}
		}

		// 6. Reset failed systemd units
		_ = exec.Command("systemctl", "--user", "reset-failed").Run()

		data := map[string]interface{}{
			"containers_pruned":      strings.TrimSpace(string(cntPruneOut)),
			"images_pruned":          strings.TrimSpace(string(imgPruneOut)),
			"root_containers_pruned": rootCntPruned,
			"root_images_pruned":     rootImgPruned,
			"cleaned_cids":           cleanedCids,
			"orphans_cleaned":        orphansCleaned,
			"timestamp":              time.Now().Format("2006-01-02 15:04:05"),
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Sweeper completato con successo: container morti e immagini orfane rimossi!",
			Data:    data,
		})
	})

	// 5a-2. API System Reload (Regenerate Quadlets + systemctl --user daemon-reload)
	mux.HandleFunc("/api/system/reload", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		home, _ := os.UserHomeDir()
		var writtenFiles []string
		cfg, _ := config.LoadConfig(getConfigPath())
		if home != "" {
			quadDir := filepath.Join(home, ".config", "containers", "systemd")
			systemdUserDir := filepath.Join(home, ".config", "systemd", "user")
			_ = os.MkdirAll(quadDir, 0755)
			_ = os.MkdirAll(systemdUserDir, 0755)
			quadlet.EnsureAllodNetwork(quadDir)

			modDir := getModulesDir()
			entries, _ := os.ReadDir(modDir)
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				modID := entry.Name()
				mPath := filepath.Join(modDir, modID, "module.yaml")
				m, err := manifest.LoadManifest(mPath)
				if err != nil {
					continue
				}

				curLevel := "off"
				if cfg != nil && cfg.Modules != nil {
					if modCfg, exists := cfg.Modules[modID]; exists && modCfg.Level != "" {
						curLevel = modCfg.Level
					}
				}

				if curLevel == "off" || curLevel == "" {
					// Clean up any stale unit files or orphan containers for disabled modules
					_ = quadlet.StopAndRemoveContainers(modID, true)
					continue
				}

				if genRes, err := quadlet.Generate(modID, m, curLevel); err == nil {
					for fname, content := range genRes.Files {
						if strings.HasSuffix(fname, ".service") {
							_ = os.WriteFile(filepath.Join(systemdUserDir, fname), []byte(content), 0644)
						}
						if err := os.WriteFile(filepath.Join(quadDir, fname), []byte(content), 0644); err == nil {
							writtenFiles = append(writtenFiles, fname)
						}
					}
				}
			}
		}

		reloadOut, _ := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput()
		_ = exec.Command("systemctl", "--user", "reset-failed").Run()

		data := map[string]interface{}{
			"written_files": writtenFiles,
			"reload_output": strings.TrimSpace(string(reloadOut)),
			"timestamp":     time.Now().Format("2006-01-02 15:04:05"),
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Quadlet rigenerati (%d unità) e daemon-reload eseguito con successo!", len(writtenFiles)),
			Data:    data,
		})
	})

	// 5a-3. API System Git Pull
	mux.HandleFunc("/api/system/git-pull", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		out, err := exec.Command("git", "pull").CombinedOutput()
		outputStr := strings.TrimSpace(string(out))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Git pull fallito: %v\n%s", err, outputStr),
				Data:    map[string]interface{}{"output": outputStr},
			})
			return
		}

		var pullReport strings.Builder
		regenerateActiveQuadlets(&pullReport, false)
		if pullReport.Len() > 0 {
			outputStr += "\n\n" + pullReport.String()
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Git pull completato con successo (configurazioni Quadlet aggiornate)",
			Data:    map[string]interface{}{"output": outputStr},
		})
	})

	// 5a-4. API System Go Build
	mux.HandleFunc("/api/system/go-build", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		// Build both allod CLI and allod-panel
		var report strings.Builder
		out1, err1 := buildGoBinary("allod", "./cmd/allod")
		report.WriteString("[go build -o allod ./cmd/allod]\n")
		report.WriteString(string(out1))

		out2, err2 := buildGoBinary("allod-panel", "./cmd/allod-panel")
		report.WriteString("\n[go build -o allod-panel ./cmd/allod-panel]\n")
		report.WriteString(string(out2))

		out3, err3 := buildGoBinary("allod-helperd", "./cmd/allod-helperd")
		report.WriteString("\n[go build -o allod-helperd ./cmd/allod-helperd]\n")
		report.WriteString(string(out3))

		if err1 != nil || err2 != nil || err3 != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Errore durante la compilazione Go",
				Data:    map[string]interface{}{"output": report.String()},
			})
			return
		}

		report.WriteString("\n✓ Compilazione completata con successo per 'allod', 'allod-panel' e 'allod-helperd'.")
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Compilazione Go completata con successo",
			Data:    map[string]interface{}{"output": report.String()},
		})
	})

	// 5a-5. API System Self-Update & Restart
	mux.HandleFunc("/api/system/self-update", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var logReport strings.Builder
		// 1. git pull
		gitOut, err := exec.Command("git", "pull").CombinedOutput()
		logReport.WriteString("[git pull]\n" + string(gitOut) + "\n")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore git pull: %v", err),
				Data:    map[string]interface{}{"output": logReport.String()},
			})
			return
		}

		// 2. go build allod-panel to temp first, then rename (atomic replace prevents ETXTBSY)
		_ = os.Remove("allod-panel.new")
		buildOut, err := buildGoBinary("allod-panel.new", "./cmd/allod-panel")
		logReport.WriteString("[go build -o allod-panel.new ./cmd/allod-panel]\n" + string(buildOut) + "\n")
		if err != nil {
			buildOut2, err2 := buildGoBinary("allod-panel", "./cmd/allod-panel")
			logReport.WriteString("[go build -o allod-panel fallback]\n" + string(buildOut2) + "\n")
			if err2 != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: fmt.Sprintf("Errore compilazione allod-panel: %v", err2),
					Data:    map[string]interface{}{"output": logReport.String()},
				})
				return
			}
		} else {
			_ = os.Remove("allod-panel")
			_ = os.Rename("allod-panel.new", "allod-panel")
			_ = os.Chmod("allod-panel", 0755)
		}

		// Build allod cli too
		_ = os.Remove("allod.new")
		buildCliOut, _ := buildGoBinary("allod.new", "./cmd/allod")
		logReport.WriteString("[go build -o allod ./cmd/allod]\n" + string(buildCliOut) + "\n")
		_ = os.Remove("allod")
		_ = os.Rename("allod.new", "allod")
		_ = os.Chmod("allod", 0755)

		// Upgrade and restart allod-helperd securely
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if resHelper, errH := UpgradeAndRestartHelper(&client, &logReport); errH == nil && resHelper.RestartQueued {
			logReport.WriteString("✓ Demone Root Helper (allod-helperd) aggiornato e riavviato!\n")
		} else if errH != nil {
			logReport.WriteString(fmt.Sprintf("ℹ️ allod-helperd: %v\n", errH))
		}

		// Sync existing family members into Linux OS so accounts like 'mario' exist in /etc/passwd
		if st, err := state.Open(dbPath); err == nil {
			if members, err := st.ListFamilyMembers(); err == nil {
				for _, m := range members {
					if errU := ensureSystemUser(&client, m.Username); errU == nil {
						logReport.WriteString(fmt.Sprintf("✓ Utente di sistema '%s' verificato nel SO.\n", m.Username))
					} else {
						logReport.WriteString(fmt.Sprintf("⚠️ Utente '%s': %v\n", m.Username, errU))
					}
				}
			}
			st.Close()
		}

		// Regenerate Quadlets for all configured active modules and restart running services (applying new ports: LAN + Mesh)
		regenerateActiveQuadlets(&logReport, true)

		logReport.WriteString("✓ Binari aggiornati. Riavvio pannello web in background...\n")

		// Send success response immediately before terminating
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Aggiornamento completato! Riavvio del pannello web e di allod-helperd in corso...",
			Data:    map[string]interface{}{"output": logReport.String()},
		})

		// Asynchronous restart after 800ms
		go func() {
			time.Sleep(800 * time.Millisecond)
			if err := exec.Command("systemctl", "--user", "restart", "allod-panel").Run(); err != nil {
				cmd := exec.Command("sh", "-c", "nohup ./allod-panel > panel.log 2>&1 &")
				_ = cmd.Start()
			}
			os.Exit(0)
		}()
	})

	// 5a-5b. API System Helper Restart
	mux.HandleFunc("/api/system/helper-restart", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var logReport strings.Builder
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		resHelper, errH := UpgradeAndRestartHelper(&client, &logReport)
		if errH != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Errore compilazione helper: " + errH.Error(),
				Data:    map[string]interface{}{"log": logReport.String(), "output": logReport.String()},
			})
			return
		}

		// Sync all family members
		if st, err := state.Open(dbPath); err == nil {
			if members, err := st.ListFamilyMembers(); err == nil {
				for _, m := range members {
					if errU := ensureSystemUser(&client, m.Username); errU == nil {
						logReport.WriteString(fmt.Sprintf("✓ Utente di sistema '%s' sincronizzato nel SO.\n", m.Username))
					} else {
						logReport.WriteString(fmt.Sprintf("⚠️ Sincronizzazione '%s': %v\n", m.Username, errU))
					}
				}
			}
			st.Close()
		}

		msg := "✓ Demone Root Helper (allod-helperd) aggiornato e riavviato!"
		if !resHelper.RestartQueued && resHelper.ManualCommand != "" {
			msg = "Compilazione helper completata. Per applicare l'aggiornamento, esegui il comando sudo install sul server."
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: msg,
			Data:    map[string]interface{}{"manual_command": resHelper.ManualCommand, "log": logReport.String(), "output": logReport.String()},
		})
	})

	// 5a-6. API System Reset Failed
	mux.HandleFunc("/api/system/reset-failed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		out, err := exec.Command("systemctl", "--user", "reset-failed").CombinedOutput()
		outputStr := strings.TrimSpace(string(out))
		if outputStr == "" {
			outputStr = "✓ systemctl --user reset-failed eseguito. Tutti i contatori di errore azzerati."
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore reset-failed: %v", err),
				Data:    map[string]interface{}{"output": outputStr},
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Reset-failed completato con successo",
			Data:    map[string]interface{}{"output": outputStr},
		})
	})

	// 5a-7. API System Modules Control (Start only configured != off, or stop all)
	mux.HandleFunc("/api/system/modules-control", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Action string `json:"action"` // "start" or "stop"
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.Action != "start" && req.Action != "stop") {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Action deve essere 'start' oppure 'stop'"})
			return
		}

		var report strings.Builder
		report.WriteString(fmt.Sprintf("=== AZIONE GLOBALE: %s ===\n", strings.ToUpper(req.Action)))

		// Read active configuration
		cfg, _ := config.LoadConfig(getConfigPath())
		modConfigs := make(map[string]string)
		if cfg != nil {
			for mName, mCfg := range cfg.Modules {
				modConfigs[mName] = mCfg.Level
			}
		}

		// Also check state.db
		if st, err := state.Open(dbPath); err == nil {
			if list, err := st.ListModules(); err == nil {
				for mName, sMod := range list {
					if _, exists := modConfigs[mName]; !exists || modConfigs[mName] == "" {
						modConfigs[mName] = sMod.Level
					}
				}
			}
			st.Close()
		}

		if req.Action == "start" {
			// Auto-regenerate Quadlets before starting so any manifest updates are applied immediately
			regenerateActiveQuadlets(&report, false)
		}

		// Read all existing modules
		modDir := getModulesDir()
		entries, _ := os.ReadDir(modDir)
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			modID := entry.Name()
			if !manifest.IsValidModule(modID) {
				continue
			}
			curLevel := modConfigs[modID]
			if curLevel == "" {
				curLevel = "off"
			}

			if req.Action == "start" {
				// USER REQUIREMENT: Only start modules configured != "off"!
				if curLevel == "off" {
					report.WriteString(fmt.Sprintf("  ⏸ %-12s SALTATO (livello: off)\n", modID))
					continue
				}

				if modID == "shares" {
					_ = exec.Command("systemctl", "start", "smbd").Run()
					report.WriteString(fmt.Sprintf("  ▶ %-12s Avviato (Samba native)\n", modID))
					continue
				}

				if modID == "network" {
					client := helper.Client{SocketPath: "/run/allod/helper.sock"}
					res, err := client.Execute("network.netbird_up", nil, false)
					if err != nil {
						client.SocketPath = "allod-helper.sock"
						res, err = client.Execute("network.netbird_up", nil, false)
					}
					if err != nil || !res.Ok {
						report.WriteString(fmt.Sprintf("  ✗ %-12s Errore avvio NetBird: %v\n", modID, err))
					} else {
						report.WriteString(fmt.Sprintf("  ▶ %-12s Avviato (NetBird native)\n", modID))
					}
					continue
				}

				_ = exec.Command("systemctl", "--user", "start", "--no-block", modID+"-postgres").Run()
				_ = exec.Command("systemctl", "--user", "start", "--no-block", modID+"-valkey").Run()
				err := exec.Command("systemctl", "--user", "start", "--no-block", modID).Run()
				if err != nil {
					report.WriteString(fmt.Sprintf("  ✗ %-12s Errore avvio: %v\n", modID, err))
				} else {
					report.WriteString(fmt.Sprintf("  ▶ %-12s Avviato (livello: %s)\n", modID, curLevel))
				}
			} else if req.Action == "stop" {
				// Stop module and its secondary containers
				if modID == "shares" {
					_ = exec.Command("systemctl", "stop", "smbd").Run()
					report.WriteString(fmt.Sprintf("  ⏹ %-12s Fermato (Samba native)\n", modID))
					continue
				}

				if modID == "network" {
					client := helper.Client{SocketPath: "/run/allod/helper.sock"}
					_, err := client.Execute("network.netbird_down", nil, false)
					if err != nil {
						client.SocketPath = "allod-helper.sock"
						_, _ = client.Execute("network.netbird_down", nil, false)
					}
					report.WriteString(fmt.Sprintf("  ⏹ %-12s Fermato (NetBird native)\n", modID))
					continue
				}

				_ = exec.Command("systemctl", "--user", "stop", modID).Run()
				_ = exec.Command("systemctl", "--user", "stop", modID+"-postgres").Run()
				_ = exec.Command("systemctl", "--user", "stop", modID+"-valkey").Run()
				report.WriteString(fmt.Sprintf("  ⏹ %-12s Fermato\n", modID))
			}
		}

		_ = exec.Command("systemctl", "--user", "reset-failed").Run()
		report.WriteString("\n✓ Operazione completata.")

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Azione %s completata per i moduli", req.Action),
			Data:    map[string]interface{}{"output": report.String()},
		})
	})

	// 5a-8. API System Enable Autostart & Linger
	mux.HandleFunc("/api/system/enable-autostart", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var report strings.Builder
		report.WriteString("=== ABILITAZIONE AVVIO AUTOMATICO AL BOOT ===\n")

		// 1. Enable linger for current user
		lingerCmd := exec.Command("loginctl", "enable-linger")
		lingerOut, err := lingerCmd.CombinedOutput()
		if err != nil {
			// Try with explicit username
			uName := os.Getenv("USER")
			if uName != "" {
				lingerOut, err = exec.Command("loginctl", "enable-linger", uName).CombinedOutput()
			}
		}
		if err != nil {
			report.WriteString(fmt.Sprintf("⚠️ loginctl enable-linger: %v (%s)\n  (Suggerimento: eseguire da terminale: sudo loginctl enable-linger $USER)\n", err, strings.TrimSpace(string(lingerOut))))
		} else {
			report.WriteString("✓ Systemd User Linger abilitato (i servizi utente e container girano 24/7 al boot senza login).\n")
		}

		// 2. Install allod-panel.service into ~/.config/systemd/user/
		home, _ := os.UserHomeDir()
		if home != "" {
			systemdUserDir := filepath.Join(home, ".config", "systemd", "user")
			_ = os.MkdirAll(systemdUserDir, 0755)

			serviceContent := `[Unit]
Description=Allod Web Dashboard Panel
After=network.target

[Service]
Type=simple
WorkingDirectory=%h/allod
ExecStart=%h/allod/allod-panel
Restart=always
RestartSec=5s

[Install]
WantedBy=default.target
`
			panelSvcPath := filepath.Join(systemdUserDir, "allod-panel.service")
			if err := os.WriteFile(panelSvcPath, []byte(serviceContent), 0644); err == nil {
				report.WriteString("✓ File allod-panel.service installato in " + panelSvcPath + "\n")
			}

			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
			enableOut, err := exec.Command("systemctl", "--user", "enable", "allod-panel").CombinedOutput()
			if err != nil {
				report.WriteString(fmt.Sprintf("⚠️ systemctl --user enable allod-panel: %v (%s)\n", err, strings.TrimSpace(string(enableOut))))
			} else {
				report.WriteString("✓ allod-panel.service abilitato in systemd (si avvierà automaticamente ad ogni reboot).\n")
			}
		}

		// 3. Try to enable smbd for Samba
		_ = exec.Command("systemctl", "enable", "smbd").Run()
		report.WriteString("✓ Servizio Samba (smbd) registrato per l'avvio.\n")

		// 4. Reset failed
		_ = exec.Command("systemctl", "--user", "reset-failed").Run()
		report.WriteString("\n✓ Configurazione completata! Al prossimo riavvio sia la dashboard che i container partiranno da soli.")

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Avvio automatico al boot configurato con successo!",
			Data:    map[string]interface{}{"output": report.String()},
		})
	})

	// 5a-9. API System Setup Status (Checks linger and systemd user services)
	mux.HandleFunc("/api/system/setup-status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		uName := os.Getenv("USER")
		if uName == "" {
			uName = "user"
		}

		// 1. Check if linger is enabled
		lingerEnabled := false
		if _, err := os.Stat("/var/lib/systemd/linger/" + uName); err == nil {
			lingerEnabled = true
		} else {
			out, err := exec.Command("loginctl", "show-user", uName, "--property=Linger").CombinedOutput()
			if err == nil && strings.Contains(string(out), "Linger=yes") {
				lingerEnabled = true
			}
		}

		// 2. Check if allod-panel.service is enabled
		panelEnabled := false
		out, err := exec.Command("systemctl", "--user", "is-enabled", "allod-panel").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "enabled" {
			panelEnabled = true
		}

		allReady := lingerEnabled && panelEnabled

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data: map[string]interface{}{
				"linger_enabled": lingerEnabled,
				"panel_enabled":  panelEnabled,
				"all_ready":      allReady,
				"user":           uName,
			},
		})
	})

	// 5a-10. API Photos & Shares Integration (Bind mount /mnt/allod-storage/photos/upload to /mnt/allod-storage/shares/photos)
	mux.HandleFunc("/api/modules/photos/shares-integration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		targetPath := "/mnt/allod-storage/shares/photos"

		if r.Method == http.MethodGet {
			isMounted := false
			if mounts, err := os.ReadFile("/proc/mounts"); err == nil {
				isMounted = strings.Contains(string(mounts), targetPath)
			}

			savedEnabled := isMounted
			if st, err := state.Open("state.db"); err == nil {
				if val, err := st.GetMeta("photos_shares_integration"); err == nil && val != "" {
					savedEnabled = (val == "true")
				}
				st.Close()
			}

			sharesActive := false
			out, err := exec.Command("systemctl", "is-active", "smbd").CombinedOutput()
			if err == nil && strings.TrimSpace(string(out)) == "active" {
				sharesActive = true
			}

			json.NewEncoder(w).Encode(PanelResponse{
				Status: "ok",
				Data: map[string]interface{}{
					"enabled":       savedEnabled,
					"mounted":       isMounted,
					"shares_active": sharesActive,
					"target_path":   targetPath,
				},
			})
			return
		}

		if r.Method == http.MethodPost {
			var req struct {
				Enabled  bool   `json:"enabled"`
				Username string `json:"username"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
				return
			}

			if st, err := state.Open("state.db"); err == nil {
				val := "false"
				if req.Enabled {
					val = "true"
				}
				_ = st.SetMeta("photos_shares_integration", val)
				st.Close()
			}

			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			bindArgs := map[string]interface{}{
				"enabled": req.Enabled,
			}
			if req.Username != "" {
				bindArgs["username"] = req.Username
			}
			resp, err := client.Execute("shares.bind_photos", bindArgs, false)

			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: fmt.Sprintf("Root Helper non raggiungibile: %v. Assicurati che allod-helperd sia avviato.", err),
				})
				return
			}

			if !resp.Ok {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: fmt.Sprintf("Errore applicazione bind mount: %s", resp.Error),
				})
				return
			}

			msg := "Collegamento Photos ➔ Shares attivato con successo!"
			if !req.Enabled {
				msg = "Collegamento Photos ➔ Shares disattivato."
			}

			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: msg,
				Data: map[string]interface{}{
					"enabled": req.Enabled,
				},
			})
			return
		}

		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	// 5a-11. API Shares Set Samba Password
	mux.HandleFunc("/api/modules/shares/set-password", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
			return
		}

		if req.Username == "" {
			req.Username = os.Getenv("USER")
			if req.Username == "" {
				req.Username = "user"
			}
		}

		if len(req.Password) < 8 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "La password deve contenere almeno 8 caratteri"})
			return
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		// Ensure system user exists in OS first
		_ = ensureSystemUser(&client, req.Username)
		resp, err := client.Execute("shares.set_password", map[string]interface{}{
			"username": req.Username,
			"password": req.Password,
		}, false)

		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Root Helper non raggiungibile: %v. Assicurati che allod-helperd sia avviato.", err),
			})
			return
		}

		if !resp.Ok {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore impostazione password Samba: %s", resp.Error),
			})
			return
		}

		// Sincronizzazione con il database di stato Allod (Family Portal & state.db)
		if st, err := state.Open(dbPath); err == nil {
			if val, _ := st.GetMeta("photos_shares_integration"); val == "true" {
				_, _ = client.Execute("shares.bind_photos", map[string]interface{}{
					"enabled":  true,
					"username": req.Username,
				}, false)
			}

			// Sincronizza anche la password del portale personale se l'utente esiste (o crealo se manca)
			m, _ := st.GetFamilyMember(req.Username)
			if m == nil {
				_ = st.CreateFamilyMember(&state.FamilyMember{
					Username:    req.Username,
					FirstName:   strings.Title(req.Username),
					Role:        "member",
					AvatarColor: "#38bdf8",
					SmbActive:   true,
				})
			}
			if salt, errSalt := panel.GenerateSalt(); errSalt == nil {
				hash := panel.HashPassword(req.Password, salt)
				saltHex := hex.EncodeToString(salt)
				_ = st.SetFamilyMemberPassword(req.Username, hash, saltHex)
			}
			st.Close()
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Password Samba per l'utente '%s' configurata con successo (condivisione privata \\\\allod\\%s abilitata)!", req.Username, req.Username),
			Data: map[string]interface{}{
				"username": req.Username,
			},
		})
	})

	// 5a-12. API Triad Status (Samba + Immich + Jellyfin)
	mux.HandleFunc("/api/triad/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		allActive, sharesOk, photosOk, mediaOk, missing, reason := getTriadStatus()
		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data: map[string]interface{}{
				"all_active":    allActive,
				"shares_active": sharesOk,
				"photos_active": photosOk,
				"media_active":  mediaOk,
				"missing":       missing,
				"reason":        reason,
			},
		})
	})

	// 5a-13. API Triad Create User (Automates SMB + Immich + Jellyfin folders and mounts)
	mux.HandleFunc("/api/triad/create-user", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		allActive, _, _, _, missing, _ := getTriadStatus()
		if !allActive {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Impossibile procedere: i seguenti servizi della Triade non sono attivi: %s. Tutti e 3 i servizi devono essere attivi per garantire la corretta impostazione di cartelle, permessi e bind-mount.", strings.Join(missing, ", ")),
			})
			return
		}

		var req struct {
			Username   string `json:"username"`
			Password   string `json:"password"`
			LinkPhotos *bool  `json:"link_photos"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
			return
		}

		req.Username = strings.ToLower(strings.TrimSpace(req.Username))
		if !validTriadUserRegex.MatchString(req.Username) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente non valido (2-32 caratteri: inizia con lettera minuscola o numero, poi lettere minuscole, numeri, '-' o '_')"})
			return
		}
		if reservedFamilyUsernames[req.Username] {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente riservato dal sistema"})
			return
		}

		if len(req.Password) < 8 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "La password deve contenere almeno 8 caratteri"})
			return
		}

		linkPhotos := true
		if req.LinkPhotos != nil {
			linkPhotos = *req.LinkPhotos
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}

		// 1. Create Linux system user
		if errUser := ensureSystemUser(&client, req.Username); errUser != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore creazione utente Linux: " + errUser.Error()})
			return
		}

		// 2. Set Samba password and create private share [<username>]
		if errSmb := client.SetSambaPassword(req.Username, req.Password); errSmb != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore configurazione password Samba: %v", errSmb),
			})
			return
		}

		// 3. Pre-create subdirectories: photos, media, documents with strict permissions (0770)
		baseDir := quadlet.ResolvedStorageBaseDir()
		userShareDir := filepath.Join(baseDir, "shares", req.Username)
		_ = os.MkdirAll(userShareDir, 0770)
		_ = os.Chmod(userShareDir, 0770)
		for _, sub := range []string{"photos", "media", "documents"} {
			subPath := filepath.Join(userShareDir, sub)
			_ = os.MkdirAll(subPath, 0770)
			_ = os.Chmod(subPath, 0770)
		}

		// 4. Pre-create Immich library folder with proper permissions (0770)
		immichUserDir := filepath.Join(baseDir, "photos", "upload", "library", req.Username)
		_ = os.MkdirAll(immichUserDir, 0770)
		_ = os.Chmod(immichUserDir, 0770)

		// 5. Execute bind mount for user photos if requested
		if linkPhotos {
			_ = client.BindPhotos(req.Username, true)
		}

		// 6. Sincronizzazione con il database di stato Allod (Family Portal)
		if st, err := state.Open(dbPath); err == nil {
			m, _ := st.GetFamilyMember(req.Username)
			if m == nil {
				_ = st.CreateFamilyMember(&state.FamilyMember{
					Username:     req.Username,
					FirstName:    strings.Title(req.Username),
					Role:         "member",
					AvatarColor:  "#38bdf8",
					SmbActive:    true,
					PhotosLinked: linkPhotos,
				})
			}
			if req.Password != "" {
				if salt, errSalt := panel.GenerateSalt(); errSalt == nil {
					hash := panel.HashPassword(req.Password, salt)
					_ = st.SetFamilyMemberPassword(req.Username, hash, hex.EncodeToString(salt))
				}
			}
			st.Close()
		}

		lanIP := panel.GetPrimaryLANIP()
		mdnsHost := "allod.local"
		if stT, errT := state.Open(dbPath); errT == nil {
			mdnsHost = panel.GetZeroConfigHostname(stT) + ".local"
			stT.Close()
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Utente Triade '%s' creato e predisposto con successo!", req.Username),
			Data: map[string]interface{}{
				"username":             req.Username,
				"smb_path":             fmt.Sprintf(`\\%s\%s`, mdnsHost, req.Username),
				"smb_path_ip":          fmt.Sprintf(`\\%s\%s`, lanIP, req.Username),
				"mdns_host":            mdnsHost,
				"lan_ip":               lanIP,
				"photos_linked":        linkPhotos,
				"immich_storage_label": req.Username,
				"jellyfin_user":        req.Username,
			},
		})
	})

	// 5a-14. API Triad List Users
	mux.HandleFunc("/api/triad/users", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		baseDir := quadlet.ResolvedStorageBaseDir()
		sharesDir := filepath.Join(baseDir, "shares")

		type TriadUserInfo struct {
			Username     string `json:"username"`
			SmbPath      string `json:"smb_path"`
			SmbPathIP    string `json:"smb_path_ip"`
			MdnsHost     string `json:"mdns_host"`
			LanIP        string `json:"lan_ip"`
			PhotosLinked bool   `json:"photos_linked"`
			HasLibrary   bool   `json:"has_library"`
		}

		var users []TriadUserInfo
		mounts, _ := os.ReadFile("/proc/mounts")
		mountsStr := string(mounts)

		lanIP := panel.GetPrimaryLANIP()
		mdnsHost := "allod.local"
		if stT, errT := state.Open(dbPath); errT == nil {
			mdnsHost = panel.GetZeroConfigHostname(stT) + ".local"
			stT.Close()
		}

		if entries, err := os.ReadDir(sharesDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				uName := e.Name()
				if uName == "public" || uName == "photos" || uName == "media" || uName == "lost+found" || strings.HasPrefix(uName, ".") {
					continue
				}

				targetMount := filepath.Join(sharesDir, uName, "photos")
				photosLinked := strings.Contains(mountsStr, targetMount)

				libraryPath := filepath.Join(baseDir, "photos", "upload", "library", uName)
				_, errLib := os.Stat(libraryPath)

				users = append(users, TriadUserInfo{
					Username:     uName,
					SmbPath:      fmt.Sprintf(`\\%s\%s`, mdnsHost, uName),
					SmbPathIP:    fmt.Sprintf(`\\%s\%s`, lanIP, uName),
					MdnsHost:     mdnsHost,
					LanIP:        lanIP,
					PhotosLinked: photosLinked,
					HasLibrary:   errLib == nil,
				})
			}
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   users,
		})
	})

	// 5a-15. API Triad Toggle Photos Link
	mux.HandleFunc("/api/triad/toggle-photos-link", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Username string `json:"username"`
			Enabled  bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
			return
		}

		req.Username = strings.ToLower(strings.TrimSpace(req.Username))
		if req.Username == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente richiesto"})
			return
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if err := client.BindPhotos(req.Username, req.Enabled); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore configurazione bind photos: %v", err),
			})
			return
		}

		msg := fmt.Sprintf("Cartella foto Immich collegata con successo su \\\\allod\\%s\\photos", req.Username)
		if !req.Enabled {
			msg = fmt.Sprintf("Collegamento foto su Samba rimosso per '%s'. Le foto rimangono protette solo nell'app Immich.", req.Username)
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: msg,
			Data: map[string]interface{}{
				"username":      req.Username,
				"photos_linked": req.Enabled,
			},
		})
	})

	// 5a-16. API Family Members List
	mux.HandleFunc("/api/family/members", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore apertura database: " + err.Error()})
			return
		}
		defer st.Close()

		baseDir := quadlet.ResolvedStorageBaseDir()
		sharesDir := filepath.Join(baseDir, "shares")
		mounts, _ := os.ReadFile("/proc/mounts")
		mountsStr := string(mounts)

		host := r.Host
		if colon := strings.Index(host, ":"); colon != -1 {
			host = host[:colon]
		}
		if host == "" {
			host = "allod"
		}

		proto := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			proto = "https"
		}

		// Auto-import any filesystem Samba users not yet in state.db (one-time migration only)
		if imported, _ := st.GetMeta("family_shares_imported"); imported != "true" {
			if entries, err := os.ReadDir(sharesDir); err == nil {
				for _, e := range entries {
					if !e.IsDir() {
						continue
					}
					uName := e.Name()
					if uName == "public" || uName == "photos" || uName == "media" || uName == "lost+found" || strings.HasPrefix(uName, ".") || strings.Contains(uName, ".deleted") {
						continue
					}
					existing, _ := st.GetFamilyMember(uName)
					if existing == nil {
						targetMount := filepath.Join(sharesDir, uName, "photos")
						isLinked := strings.Contains(mountsStr, targetMount)
						_ = st.CreateFamilyMember(&state.FamilyMember{
							Username:     uName,
							FirstName:    strings.Title(uName),
							LastName:     "",
							Role:         "member",
							AvatarColor:  "#38bdf8",
							SmbActive:    true,
							PhotosLinked: isLinked,
						})
					}
				}
			}
			_ = st.SetMeta("family_shares_imported", "true")
		}

		members, err := st.ListFamilyMembers()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore lettura membri: " + err.Error()})
			return
		}

		lanIP := panel.GetPrimaryLANIP()
		mdnsHost := panel.GetZeroConfigHostname(st) + ".local"

		type FamilyMemberDTO struct {
			ID           int64  `json:"id"`
			Username     string `json:"username"`
			FirstName    string `json:"first_name"`
			LastName     string `json:"last_name"`
			DisplayName  string `json:"display_name"`
			Email        string `json:"email"`
			Role         string `json:"role"`
			AvatarColor  string `json:"avatar_color"`
			Notes        string `json:"notes"`
			SmbPath      string `json:"smb_path"`
			SmbPathIP    string `json:"smb_path_ip"`
			MdnsHost     string `json:"mdns_host"`
			LanIP        string `json:"lan_ip"`
			SmbActive    bool   `json:"smb_active"`
			PhotosLinked bool   `json:"photos_linked"`
			HasLibrary   bool   `json:"has_library"`
			HasInvite    bool   `json:"has_invite"`
			InviteURL    string `json:"invite_url,omitempty"`
			CreatedAt    string `json:"created_at"`
		}

		var dtos []FamilyMemberDTO
		for _, m := range members {
			targetMount := filepath.Join(sharesDir, m.Username, "photos")
			photosLinked := strings.Contains(mountsStr, targetMount)

			libraryPath := filepath.Join(baseDir, "photos", "upload", "library", m.Username)
			_, errLib := os.Stat(libraryPath)

			disp := m.FirstName
			if m.LastName != "" {
				disp += " " + m.LastName
			}

			var inviteURL string
			hasInvite := false
			if m.OnboardingToken != "" && m.OnboardingExpires != nil && time.Now().Before(*m.OnboardingExpires) {
				hasInvite = true
				inviteURL = fmt.Sprintf("%s://%s/portal?invite=%s", proto, r.Host, m.OnboardingToken)
			}

			dtos = append(dtos, FamilyMemberDTO{
				ID:           m.ID,
				Username:     m.Username,
				FirstName:    m.FirstName,
				LastName:     m.LastName,
				DisplayName:  disp,
				Email:        m.Email,
				Role:         m.Role,
				AvatarColor:  m.AvatarColor,
				Notes:        m.Notes,
				SmbPath:      fmt.Sprintf(`\\%s\%s`, mdnsHost, m.Username),
				SmbPathIP:    fmt.Sprintf(`\\%s\%s`, lanIP, m.Username),
				MdnsHost:     mdnsHost,
				LanIP:        lanIP,
				SmbActive:    m.SmbActive,
				PhotosLinked: photosLinked,
				HasLibrary:   errLib == nil,
				HasInvite:    hasInvite,
				InviteURL:    inviteURL,
				CreatedAt:    m.CreatedAt.Format("02/01/2006"),
			})
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   dtos,
		})
	})

	// 5a-17. API Family Member Create
	mux.HandleFunc("/api/family/create", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		allActive, _, _, _, _, reason := getTriadStatus()
		if !allActive {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Impossibile creare il membro: i 3 moduli della Triade devono essere tutti operativi. %s", reason),
			})
			return
		}

		var req struct {
			Username       string `json:"username"`
			FirstName      string `json:"first_name"`
			LastName       string `json:"last_name"`
			Email          string `json:"email"`
			Role           string `json:"role"`
			AvatarColor    string `json:"avatar_color"`
			Notes          string `json:"notes"`
			Password       string `json:"password"`
			LinkPhotos     *bool  `json:"link_photos"`
			GenerateInvite bool   `json:"generate_invite"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
			return
		}

		req.Username = strings.ToLower(strings.TrimSpace(req.Username))
		req.FirstName = strings.TrimSpace(req.FirstName)
		req.LastName = strings.TrimSpace(req.LastName)
		req.Email = strings.TrimSpace(req.Email)

		if req.Username == "" || !validTriadUserRegex.MatchString(req.Username) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente non valido (2-32 caratteri: inizia con lettera minuscola o numero, poi lettere minuscole, numeri, '-' o '_')"})
			return
		}
		if reservedFamilyUsernames[req.Username] {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente riservato dal sistema"})
			return
		}

		if req.FirstName == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Il nome è obbligatorio"})
			return
		}

		if req.Password != "" && len(req.Password) < 8 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "La password deve contenere almeno 8 caratteri"})
			return
		}

		// If no password provided, always generate an invite link for autonomous onboarding
		if req.Password == "" {
			req.GenerateInvite = true
		}

		linkPhotos := true
		if req.LinkPhotos != nil {
			linkPhotos = *req.LinkPhotos
		}

		if req.Role == "" {
			req.Role = "member"
		}
		if req.AvatarColor == "" {
			req.AvatarColor = "#38bdf8"
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore database: " + err.Error()})
			return
		}
		defer st.Close()

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}

		// 1. Create Linux system user
		if errU := ensureSystemUser(&client, req.Username); errU != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore registrazione utente Linux: " + errU.Error()})
			return
		}

		// 2. Set Samba password if provided
		if req.Password != "" {
			if errSmb := client.SetSambaPassword(req.Username, req.Password); errSmb != nil {
				// Retry with auto-heal
				_ = ensureSystemUser(&client, req.Username)
				if errRetry := client.SetSambaPassword(req.Username, req.Password); errRetry != nil {
					w.WriteHeader(http.StatusInternalServerError)
					json.NewEncoder(w).Encode(PanelResponse{
						Status:  "error",
						Message: fmt.Sprintf("Errore configurazione password Samba: %v", errRetry),
					})
					return
				}
			}
		}

		// 3. Pre-create subdirectories: photos, media, documents with strict permissions (0770)
		baseDir := quadlet.ResolvedStorageBaseDir()
		userShareDir := filepath.Join(baseDir, "shares", req.Username)
		_ = os.MkdirAll(userShareDir, 0770)
		_ = os.Chmod(userShareDir, 0770)
		for _, sub := range []string{"photos", "media", "documents"} {
			subPath := filepath.Join(userShareDir, sub)
			_ = os.MkdirAll(subPath, 0770)
			_ = os.Chmod(subPath, 0770)
		}

		// 4. Pre-create Immich library folder with proper permissions (0770)
		immichUserDir := filepath.Join(baseDir, "photos", "upload", "library", req.Username)
		_ = os.MkdirAll(immichUserDir, 0770)
		_ = os.Chmod(immichUserDir, 0770)

		// 5. Execute bind mount for user photos if requested
		if linkPhotos {
			_ = client.BindPhotos(req.Username, true)
		}

		// 6. Save member in state.db
		member := &state.FamilyMember{
			Username:     req.Username,
			FirstName:    req.FirstName,
			LastName:     req.LastName,
			Email:        req.Email,
			Role:         req.Role,
			AvatarColor:  req.AvatarColor,
			Notes:        req.Notes,
			SmbActive:    true,
			PhotosLinked: linkPhotos,
		}

		if req.Password != "" {
			if salt, errSalt := panel.GenerateSalt(); errSalt == nil {
				member.PasswordSalt = hex.EncodeToString(salt)
				member.PasswordHash = panel.HashPassword(req.Password, salt)
			}
		}

		if err := st.CreateFamilyMember(member); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore salvataggio membro: " + err.Error()})
			return
		}

		var inviteToken string
		var inviteURL string
		proto := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			proto = "https"
		}
		lanIP := panel.GetPrimaryLANIP()
		mdnsHost := panel.GetZeroConfigHostname(st) + ".local"

		if req.GenerateInvite {
			token, errTok := st.CreateResetToken(req.Username, 72*time.Hour)
			if errTok == nil {
				inviteToken = token
				inviteURL = fmt.Sprintf("%s://%s/portal?invite=%s", proto, r.Host, token)
			}
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Membro della famiglia '%s %s' (%s) creato con successo!", req.FirstName, req.LastName, req.Username),
			Data: map[string]interface{}{
				"username":             req.Username,
				"first_name":           req.FirstName,
				"last_name":            req.LastName,
				"role":                 req.Role,
				"smb_path":             fmt.Sprintf(`\\%s\%s`, mdnsHost, req.Username),
				"smb_path_ip":          fmt.Sprintf(`\\%s\%s`, lanIP, req.Username),
				"mdns_host":            mdnsHost,
				"lan_ip":               lanIP,
				"photos_linked":        linkPhotos,
				"has_invite":           req.GenerateInvite,
				"invite_token":         inviteToken,
				"invite_url":           inviteURL,
				"immich_storage_label": req.Username,
				"jellyfin_user":        req.Username,
			},
		})
	})

	// 5a-18. API Family Generate Reset Link
	mux.HandleFunc("/api/family/generate-reset-link", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Username string `json:"username"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Username == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente richiesto"})
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore database: " + err.Error()})
			return
		}
		defer st.Close()

		token, err := st.CreateResetToken(req.Username, 48*time.Hour)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		proto := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			proto = "https"
		}
		inviteURL := fmt.Sprintf("%s://%s/portal?invite=%s", proto, r.Host, token)

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Link di invito/ripristino generato con successo!",
			Data: map[string]interface{}{
				"username":   req.Username,
				"token":      token,
				"invite_url": inviteURL,
				"expires_in": "48 ore",
			},
		})
	})

	// 5a-18b. API Family Set Member Password (Admin Direct Password Setup)
	mux.HandleFunc("/api/family/set-password", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido"})
			return
		}

		req.Username = strings.ToLower(strings.TrimSpace(req.Username))
		if req.Username == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente richiesto"})
			return
		}

		if len(req.Password) < 8 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "La password deve contenere almeno 8 caratteri"})
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore database: " + err.Error()})
			return
		}
		defer st.Close()

		member, errM := st.GetFamilyMember(req.Username)
		if errM != nil || member == nil {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Membro '%s' non trovato", req.Username)})
			return
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		// Ensure system user exists in Linux
		_ = ensureSystemUser(&client, req.Username)

		// Set Samba password via root helper
		errSmb := client.SetSambaPassword(req.Username, req.Password)
		if errSmb != nil {
			// Retry once
			_ = ensureSystemUser(&client, req.Username)
			errSmb = client.SetSambaPassword(req.Username, req.Password)
		}
		if errSmb != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore aggiornamento password Samba: %v", errSmb),
			})
			return
		}

		// Update PBKDF2 hash in state.db
		salt, errSalt := panel.GenerateSalt()
		if errSalt != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore generazione salt crittografico"})
			return
		}
		hash := panel.HashPassword(req.Password, salt)
		if errP := st.SetFamilyMemberPassword(req.Username, hash, hex.EncodeToString(salt)); errP != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore salvataggio password nel database: " + errP.Error()})
			return
		}

		// Consume/invalidate any pending onboarding token and revoke existing sessions for this user
		if member.OnboardingToken != "" {
			_ = st.ConsumeResetToken(member.OnboardingToken)
		}
		_ = st.DeleteSessionsForUser("family", req.Username)

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Password per l'utente '%s' impostata e sincronizzata con successo sia per Samba sia per il Portale Personale!", req.Username),
			Data: map[string]interface{}{
				"username": req.Username,
			},
		})
	})

	// 5a-19. API Family Member Delete
	mux.HandleFunc("/api/family/delete", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Username string `json:"username"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Username == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente richiesto"})
			return
		}
		req.Username = strings.ToLower(strings.TrimSpace(req.Username))
		if !validTriadUserRegex.MatchString(req.Username) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome utente non valido"})
			return
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		// 1. Unbind photos
		_ = client.BindPhotos(req.Username, false)

		// 2. Remove user from Samba via helper (must succeed before DB/dir cleanup)
		if err := client.DeleteSambaUser(req.Username); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Rimozione Samba fallita: %v", err),
			})
			return
		}

		// 3. Remove Linux family user (non-fatal warning if helper fails)
		var warn string
		if err := client.DeleteUser(req.Username); err != nil {
			warn = fmt.Sprintf(" (avviso utente Linux: %v)", err)
		}

		// 4. Delete member, revoke sessions, and lock auto-import
		st, err := state.Open(dbPath)
		if err == nil {
			_ = st.DeleteFamilyMember(req.Username)
			_ = st.DeleteSessionsForUser("family", req.Username)
			_ = st.SetMeta("family_shares_imported", "true")
			st.Close()
		}

		// 5. Rename user shares directory to avoid re-detection
		baseDir := quadlet.ResolvedStorageBaseDir()
		userShareDir := filepath.Join(baseDir, "shares", req.Username)
		_ = os.Rename(userShareDir, userShareDir+".deleted."+time.Now().Format("20060102150405"))

		msg := fmt.Sprintf("Membro della famiglia '%s' rimosso con successo.", req.Username)
		if warn != "" {
			msg += warn
		}
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: msg,
		})
	})

	// 5a-20. API Portal Verify Token
	mux.HandleFunc("/api/portal/verify-token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		token := r.URL.Query().Get("token")
		if token == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Token mancante"})
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore database: " + err.Error()})
			return
		}
		defer st.Close()

		member, err := st.ValidateResetToken(token)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data: map[string]interface{}{
				"username":   member.Username,
				"first_name": member.FirstName,
				"last_name":  member.LastName,
				"role":       member.Role,
			},
		})
	})

	// 5a-21. API Portal Set Password
	mux.HandleFunc("/api/portal/set-password", HandlePortalSetPassword(dbPath, ensureSystemUser))

	// 5a-22. API Zero-Config Status
	mux.HandleFunc("/api/zeroconfig/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		res, err := client.Execute("network.zeroconfig_status", nil, false)
		if err != nil {
			client.SocketPath = "allod-helper.sock"
			res, err = client.Execute("network.zeroconfig_status", nil, false)
		}
		if err == nil && res.Ok {
			var stMap map[string]interface{}
			if errU := json.Unmarshal([]byte(res.Output), &stMap); errU == nil {
				json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: stMap})
				return
			}
		}

		// Fallback local detection
		lanIP := panel.GetPrimaryLANIP()
		netbirdIP := panel.GetNetBirdIP()
		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data: map[string]interface{}{
				"mdns_name":       "allod.local",
				"netbios_name":    "ALLOD",
				"lan_ip":          lanIP,
				"netbird_ip":      netbirdIP,
				"netbird_active":  netbirdIP != "",
				"avahi_installed": false,
				"avahi_active":    false,
				"wsdd_installed":  false,
				"wsdd_active":     false,
				"status":          "inactive",
			},
		})
	})

	// 5a-23. API Zero-Config Setup / Configure
	mux.HandleFunc("/api/zeroconfig/setup", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		st, _ := state.Open(dbPath)
		hostname := "allod"
		if st != nil {
			hostname = panel.GetZeroConfigHostname(st)
			st.Close()
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		res, err := client.Execute("network.zeroconfig_setup", map[string]interface{}{
			"hostname": hostname,
		}, false)
		if err != nil {
			client.SocketPath = "allod-helper.sock"
			res, err = client.Execute("network.zeroconfig_setup", map[string]interface{}{
				"hostname": hostname,
			}, false)
		}

		if err != nil || !res.Ok {
			errMsg := "Errore configurazione zero-config"
			if err != nil {
				errMsg = err.Error()
			} else if res.Error != "" {
				errMsg = res.Error
			}
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: errMsg})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: res.Output,
			Data: map[string]interface{}{
				"hostname": hostname + ".local",
				"plan":     res.Plan,
			},
		})
	})

	// 5a-24. API Zero-Config Restart WSDD
	mux.HandleFunc("/api/zeroconfig/restart-wsdd", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		res, err := client.Execute("service.restart", map[string]interface{}{
			"unit": "wsdd",
		}, false)
		if err != nil {
			client.SocketPath = "allod-helper.sock"
			res, err = client.Execute("service.restart", map[string]interface{}{
				"unit": "wsdd",
			}, false)
		}

		if err != nil || !res.Ok {
			errMsg := "Errore riavvio WSDD"
			if err != nil {
				errMsg = err.Error()
			} else if res.Error != "" {
				errMsg = res.Error
			}
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: errMsg})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Servizio WSDD riavviato con successo!",
			Data:    res.Output,
		})
	})

	// 5b. API Storage Init
	mux.HandleFunc("/api/storage/init", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Disks       []string `json:"disks"`
			Mode        string   `json:"mode"`
			Mount       string   `json:"mount"`
			ConfirmWipe bool     `json:"confirm_wipe"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// Optional body
		}
		if !req.ConfirmWipe {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Operazione distruttiva: confirm_wipe obbligatorio",
			})
			return
		}

		if len(req.Disks) == 0 {
			topo := preflight.DetectStorageTopology()
			for _, d := range topo.DataDisks {
				req.Disks = append(req.Disks, d.Name)
			}
		}

		if len(req.Disks) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nessun disco dati secondario rilevato"})
			return
		}

		if req.Mode == "" {
			if len(req.Disks) >= 2 {
				req.Mode = "raid1"
			} else {
				req.Mode = "single"
			}
		}
		if req.Mount == "" {
			req.Mount = "/mnt/allod-storage"
		}

		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if err := client.InitStorage(req.Mode, req.Disks, req.Mount, os.Getenv("USER"), req.ConfirmWipe); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Errore inizializzazione storage: %v", err),
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Pool Btrfs %s inizializzato con successo su %s!", strings.ToUpper(req.Mode), req.Mount),
		})
	})

	// 5c. API Storage Diagnostics (Live Btrfs usage & device stats)
	mux.HandleFunc("/api/storage/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		mountPoint := "/mnt/allod-storage"
		var usageStr, statsStr, dfStr string
		var smartData []*helper.SmartReport
		isMounted := true

		// Try privileged helper first for 100% complete root device stats, chunks, and SMART telemetry
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if output, err := client.StorageDiagnostics(mountPoint); err == nil && output != "" {
			var diagData struct {
				Usage string                `json:"usage"`
				Stats string                `json:"stats"`
				Df    string                `json:"df"`
				Smart []*helper.SmartReport `json:"smart"`
			}
			if err := json.Unmarshal([]byte(output), &diagData); err == nil {
				usageStr = diagData.Usage
				statsStr = diagData.Stats
				dfStr = diagData.Df
				smartData = diagData.Smart
			}
		}

		// Fallback to unprivileged exec if helper didn't provide results
		if usageStr == "" {
			usageOut, err := exec.Command("btrfs", "filesystem", "usage", mountPoint).CombinedOutput()
			if err != nil {
				usageOut = []byte(fmt.Sprintf("btrfs filesystem usage error: %v\nOutput: %s", err, string(usageOut)))
			}
			usageStr = string(usageOut)
			isMounted = (err == nil)
		}

		if statsStr == "" {
			statsOut, err := exec.Command("btrfs", "device", "stats", mountPoint).CombinedOutput()
			if err != nil {
				statsOut = []byte(fmt.Sprintf("btrfs device stats error: %v\nOutput: %s", err, string(statsOut)))
			}
			statsStr = string(statsOut)
		}

		if dfStr == "" {
			dfOut, err := exec.Command("btrfs", "filesystem", "df", mountPoint).CombinedOutput()
			if err != nil {
				dfOut = []byte(fmt.Sprintf("btrfs filesystem df error: %v\nOutput: %s", err, string(dfOut)))
			}
			dfStr = string(dfOut)
		}

		if len(smartData) == 0 && statsStr != "" {
			smartData = helper.CollectStorageSmartReports(statsStr)
		}
		if len(smartData) == 0 {
			topo := preflight.DetectStorageTopology()
			for _, d := range topo.DataDisks {
				if rep, err := client.SmartRead(d.Name); err == nil && rep != nil {
					smartData = append(smartData, rep)
				}
			}
		}
		if smartData == nil {
			smartData = []*helper.SmartReport{}
		}

		data := map[string]interface{}{
			"mount_point": mountPoint,
			"usage":       usageStr,
			"stats":       statsStr,
			"df":          dfStr,
			"smart":       smartData,
			"is_mounted":  isMounted,
			"timestamp":   time.Now().Format("2006-01-02 15:04:05"),
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: data})
	})

	// 5d. API Module Diagnostics (Live systemd status & container logs)
	mux.HandleFunc("/api/modules/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		modName := r.URL.Query().Get("module")
		if modName == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Missing module query parameter"})
			return
		}
		if !requireValidModule(w, modName) {
			return
		}

		var statusOut, logsOut []byte
		if modName == "shares" {
			statusOut, _ = exec.Command("systemctl", "status", "smbd").CombinedOutput()
			if len(statusOut) == 0 {
				statusOut, _ = exec.Command("systemctl", "status", "smb").CombinedOutput()
			}
			logsOut, _ = exec.Command("journalctl", "-u", "smbd", "-n", "30", "--no-pager").CombinedOutput()
			if len(logsOut) == 0 || strings.Contains(string(logsOut), "No entries") {
				logsOut, _ = exec.Command("testparm", "-s").CombinedOutput()
			}
		} else if modName == "network" {
			client := helper.Client{SocketPath: "/run/allod/helper.sock"}
			statusRes, errS := client.Execute("network.netbird_cli", map[string]interface{}{"command": "status_detail"}, false)
			if errS != nil {
				client.SocketPath = "allod-helper.sock"
				statusRes, errS = client.Execute("network.netbird_cli", map[string]interface{}{"command": "status_detail"}, false)
			}
			if errS == nil && statusRes.Ok && len(statusRes.Output) > 0 && !strings.Contains(statusRes.Output, "cannot exec in a stopped container") {
				statusOut = []byte(statusRes.Output)
			} else {
				ctxSys, cancelSys := context.WithTimeout(r.Context(), 3*time.Second)
				sysOut, _ := exec.CommandContext(ctxSys, "systemctl", "status", "netbird").CombinedOutput()
				cancelSys()
				if len(sysOut) > 0 {
					statusOut = sysOut
				} else if iface, err := net.InterfaceByName("wt0"); err == nil {
					statusOut = []byte(fmt.Sprintf("✓ Interfaccia kernel wt0 attiva (MTU: %d, Flags: %v)\nNetBird WireGuard mesh attivo a livello host.", iface.MTU, iface.Flags))
				} else {
					errMsg := statusRes.Error
					if errMsg == "" && len(statusRes.Output) > 0 {
						errMsg = statusRes.Output
					}
					statusOut = []byte("NetBird non attivo o in attesa di avvio.\n" + errMsg)
				}
			}

			logsRes, errL := client.Execute("network.netbird_cli", map[string]interface{}{"command": "logs"}, false)
			if errL != nil {
				client.SocketPath = "allod-helper.sock"
				logsRes, errL = client.Execute("network.netbird_cli", map[string]interface{}{"command": "logs"}, false)
			}
			if errL == nil && logsRes.Ok && len(logsRes.Output) > 0 {
				logsOut = []byte(logsRes.Output)
			} else {
				ctxJ, cancelJ := context.WithTimeout(r.Context(), 3*time.Second)
				logsOut, _ = exec.CommandContext(ctxJ, "journalctl", "-u", "netbird", "-n", "30", "--no-pager").CombinedOutput()
				cancelJ()
				if len(logsOut) == 0 || strings.Contains(string(logsOut), "No entries") {
					ctxP, cancelP := context.WithTimeout(r.Context(), 3*time.Second)
					logsOut, _ = exec.CommandContext(ctxP, "podman", "logs", "--tail", "30", "allod-netbird").CombinedOutput()
					cancelP()
				}
			}
		} else {
			statusOut, _ = exec.Command("systemctl", "--user", "status", modName).CombinedOutput()
			logsOut, _ = exec.Command("podman", "logs", "--tail", "30", modName).CombinedOutput()
			if len(logsOut) == 0 || strings.Contains(string(logsOut), "no container") {
				logsOut, _ = exec.Command("podman", "logs", "--tail", "30", "systemd-"+modName).CombinedOutput()
			}
			if len(logsOut) == 0 || strings.Contains(string(logsOut), "no container") {
				logsOut, _ = exec.Command("journalctl", "--user", "-u", modName, "-n", "30", "--no-pager").CombinedOutput()
			}

			// If the module has sidecar or dependency units (e.g. search-valkey, photos-valkey, photos-postgres, allod-network), append their diagnostics
			sidecars := []string{modName + "-valkey", modName + "-postgres", modName + "-chroma", modName + "-searxng", "allod-network"}
			for _, sc := range sidecars {
				scStatus, _ := exec.Command("systemctl", "--user", "status", sc).CombinedOutput()
				scStatusStr := string(scStatus)
				if len(scStatus) > 0 && !strings.Contains(scStatusStr, "could not be found") && !strings.Contains(scStatusStr, "not found") {
					statusOut = append(statusOut, []byte(fmt.Sprintf("\n\n=== ⚙️ Dipendenza / Sidecar Systemd (%s): ===\n", sc))...)
					statusOut = append(statusOut, scStatus...)

					scLogs, _ := exec.Command("journalctl", "--user", "-u", sc, "-n", "30", "--no-pager").CombinedOutput()
					if len(scLogs) > 0 && !strings.Contains(string(scLogs), "No entries") {
						logsOut = append(logsOut, []byte(fmt.Sprintf("\n\n=== 📜 Log Dipendenza / Sidecar (%s): ===\n", sc))...)
						logsOut = append(logsOut, scLogs...)
					}
				}
			}
		}

		data := map[string]interface{}{
			"module":      modName,
			"status_text": string(statusOut),
			"logs":        string(logsOut),
			"timestamp":   time.Now().Format("2006-01-02 15:04:05"),
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: data})
	})

	mux.HandleFunc("/api/modules/odysseus/temp-password", handleOdysseusTempPassword)
	mux.HandleFunc("/api/modules/odysseus/update", handleOdysseusUpdate)

	// API Module Updates: Check update availability across all modules
	mux.HandleFunc("/api/modules/updates", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cfg, err := config.LoadConfig(getConfigPath())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore configurazione: " + err.Error()})
			return
		}
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		u := updater.NewUpdater("out_quadlet")
		updates := u.CheckUpdates(getModulesDir(), cfg, st)
		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   updates,
		})
	})

	// API Module Updates: Target setter (useful for manual updates or test simulations)
	mux.HandleFunc("/api/modules/updates/target", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Module string `json:"module"`
			Target string `json:"target"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Module == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Parametri non validi"})
			return
		}
		if !requireValidModule(w, req.Module) {
			return
		}
		target := strings.TrimSpace(req.Target)
		if !requireValidModuleTag(w, target) {
			return
		}
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		key := "module_update_target_" + req.Module
		_ = st.SetMeta(key, target)
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Target aggiornamento per '%s' impostato a '%s'", req.Module, target),
		})
	})

	// API Module Updates: Execute transactional update with automatic rollback
	mux.HandleFunc("/api/modules/update", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module     string `json:"module"`
			TargetTag  string `json:"target_tag"`
			CustomPath string `json:"custom_path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Module == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Parametro 'module' obbligatorio"})
			return
		}
		if !requireValidModule(w, req.Module) {
			return
		}
		req.TargetTag = strings.TrimSpace(req.TargetTag)
		if !requireValidModuleTag(w, req.TargetTag) {
			return
		}

		if req.Module == "odysseus" {
			det := detectOdysseus(strings.TrimSpace(req.CustomPath))
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
			defer cancel()
			rep := executeOdysseusUpdate(ctx, det)
			if !rep.Success {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: "Aggiornamento Odysseus completato con anomalie.",
					Data:    rep,
				})
				return
			}
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: "Odysseus aggiornato con successo!",
				Data:    rep,
			})
			return
		}

		cfg, err := config.LoadConfig(getConfigPath())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore configurazione: " + err.Error()})
			return
		}
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()

		u := updater.NewUpdater("out_quadlet")
		report, err := u.ExecuteUpdate(ctx, req.Module, req.TargetTag, getModulesDir(), cfg, st)
		if err != nil || (report != nil && !report.Success) {
			w.WriteHeader(http.StatusInternalServerError)
			errMsg := "Aggiornamento fallito"
			if err != nil {
				errMsg = err.Error()
			} else if report != nil && report.ErrorMessage != "" {
				errMsg = report.ErrorMessage
			}
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: errMsg,
				Data:    report,
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Modulo '%s' aggiornato con successo alla versione %s!", req.Module, report.TargetTag),
			Data:    report,
		})
	})

	// 5e. API Network Status & NetBird Control (extracted to internal/panel/network.go)
	panel.RegisterNetworkRoutes(mux, &panel.NetworkHandler{
		GetConfigPath: getConfigPath,
		GetModulesDir: getModulesDir,
		Helper:        &helper.Client{SocketPath: "/run/allod/helper.sock"},
	})

	// 5f. API Speedtest (Ping, Download, Upload)
	mux.HandleFunc("/api/speedtest/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "timestamp": time.Now().UnixMilli()})
	})

	mux.HandleFunc("/api/speedtest/download", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")

		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = byte(i % 256)
		}

		totalChunks := 480 // ~30 MB stream for high-speed measurement
		flusher, ok := w.(http.Flusher)
		for i := 0; i < totalChunks; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if ok && i%10 == 0 {
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("/api/speedtest/upload", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		start := time.Now()
		bytesRead, _ := io.Copy(io.Discard, io.LimitReader(r.Body, 100*1024*1024))
		duration := time.Since(start)

		mbps := 0.0
		if duration.Seconds() > 0 && bytesRead > 0 {
			mbps = (float64(bytesRead) * 8.0) / (duration.Seconds() * 1000 * 1000)
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "ok",
			"bytes":      bytesRead,
			"duration_s": duration.Seconds(),
			"mbps":       mbps,
		})
	})

	// 6. API Modules Set Level
	mux.HandleFunc("/api/modules/set", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module     string `json:"module"`
			Level      string `json:"level"`
			AcceptRisk bool   `json:"accept_risk"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Invalid JSON"})
			return
		}
		if !requireValidModule(w, req.Module) {
			return
		}

		cfgPath := getConfigPath()
		cfg, err := config.LoadConfig(cfgPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		mPath := filepath.Join(getModulesDir(), req.Module, "module.yaml")
		m, err := manifest.LoadManifest(mPath)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo inesistente: " + err.Error()})
			return
		}
		if m.ID != req.Module {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo non valido o non consentito"})
			return
		}

		if req.Level != "off" {
			if _, exists := m.Levels[req.Level]; !exists {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Livello '%s' non valido", req.Level)})
				return
			}
		}

		res := preflight.Check(cfg, req.Module, m, req.Level)
		if !res.Pass && !req.AcceptRisk {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(PanelResponse{Status: "rejected", Message: res.Message, Data: res.Message})
			return
		}

		if cfg.Modules == nil {
			cfg.Modules = make(map[string]config.ModuleConfig)
		}
		modCfg := cfg.Modules[req.Module]
		modCfg.Level = req.Level
		cfg.Modules[req.Module] = modCfg

		if err := cfg.Save(cfgPath); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		home, _ := os.UserHomeDir()
		if home != "" {
			quadDir := filepath.Join(home, ".config", "containers", "systemd")
			systemdUserDir := filepath.Join(home, ".config", "systemd", "user")
			_ = os.MkdirAll(quadDir, 0755)
			_ = os.MkdirAll(systemdUserDir, 0755)
			if req.Level == "off" {
				if req.Module == "network" {
					client := helper.Client{SocketPath: "/run/allod/helper.sock"}
					_, _ = client.Execute("network.netbird_down", nil, false)
				} else if req.Module == "shares" {
					client := helper.Client{SocketPath: "/run/allod/helper.sock"}
					_, _ = client.Execute("shares.apply", map[string]interface{}{
						"name":    "shares",
						"path":    "/mnt/allod-storage/shares",
						"enabled": false,
					}, false)
				}
				_ = quadlet.StopAndRemoveContainers(req.Module, true)
			} else {
				hClient := helper.Client{SocketPath: "/run/allod/helper.sock"}
				if res, err := hClient.Execute("storage.prepare_module", map[string]interface{}{"module": req.Module}, false); err != nil || !res.Ok {
					hClient.SocketPath = "allod-helper.sock"
					if res, err = hClient.Execute("storage.prepare_module", map[string]interface{}{"module": req.Module}, false); err != nil || !res.Ok {
						hClient.SocketPath = "/run/allod/helper.sock"
						if res, err = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false); err != nil || !res.Ok {
							hClient.SocketPath = "allod-helper.sock"
							_, _ = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false)
						}
					}
				}
				quadlet.EnsureAllodNetwork(quadDir)
				if genRes, err := quadlet.Generate(req.Module, m, req.Level); err == nil {
					for fname, content := range genRes.Files {
						if strings.HasSuffix(fname, ".service") {
							_ = os.WriteFile(filepath.Join(systemdUserDir, fname), []byte(content), 0644)
						}
						_ = os.WriteFile(filepath.Join(quadDir, fname), []byte(content), 0644)
					}
				}
			}
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Message: fmt.Sprintf("Modulo %s impostato a %s", req.Module, req.Level)})
	})

	// 6c. API Purge Module (Clean restart / reset with double-lock safety)
	mux.HandleFunc("/api/modules/purge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module string `json:"module"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Module == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo non specificato"})
			return
		}

		if !manifest.IsValidModule(req.Module) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Modulo non valido o non consentito"})
			return
		}
		if req.Module == "backup" || req.Module == "shares" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: fmt.Sprintf("Il purge di '%s' dal pannello è disabilitato per sicurezza. Esegui da terminale: sudo allod purge %s", req.Module, req.Module),
			})
			return
		}

		modID := req.Module

		// 1. Forcibly stop and remove Podman containers and Quadlet units
		_ = quadlet.StopAndRemoveContainers(modID, true)

		// 5. Clean state.db entry
		if st, err := state.Open(dbPath); err == nil {
			st.DeleteModule(modID)
			st.Close()
		}

		// 6. Clean and re-initialize storage folder
		home, _ := os.UserHomeDir()
		baseDir := "/mnt/allod-storage"
		if _, err := os.Stat(baseDir); err != nil {
			baseDir = filepath.Join(home, ".local", "share", "allod", "storage")
		}
		modStorage := filepath.Join(baseDir, modID)
		_ = exec.Command("podman", "unshare", "rm", "-rf", modStorage).Run()
		_ = os.RemoveAll(modStorage)

		// Ask root helper to cleanly purge any leftover files and re-initialize group directories and templates
		hClient := helper.Client{SocketPath: "/run/allod/helper.sock"}
		if res, err := hClient.Execute("storage.prepare_module", map[string]interface{}{"module": modID, "clean": true}, false); err != nil || !res.Ok {
			hClient.SocketPath = "allod-helper.sock"
			if res, err = hClient.Execute("storage.prepare_module", map[string]interface{}{"module": modID, "clean": true}, false); err != nil || !res.Ok {
				hClient.SocketPath = "/run/allod/helper.sock"
				if res, err = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false); err != nil || !res.Ok {
					hClient.SocketPath = "allod-helper.sock"
					_, _ = hClient.Execute("storage.scan_datasets", map[string]interface{}{"storage_root": "/mnt/allod-storage"}, false)
				}
			}
		}

		quadlet.EnsureStorageDirectories(modID)

		// 7. Daemon reload
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Modulo '%s' cancellato e ripristinato con successo. Cartelle pulite su %s.", modID, modStorage),
		})
	})

	// 7. API Ring Status
	mux.HandleFunc("/api/ring", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cfg, _ := config.LoadConfig(getConfigPath())
		topo, isStandalone := getRingTopology(cfg)

		placements := topo.CalculatePlacement()

		data := map[string]interface{}{
			"name":            topo.Name,
			"target_replicas": topo.TargetReplicas,
			"members":         topo.Members,
			"placements":      placements,
			"is_standalone":   isStandalone,
			"local_node":      getLocalNodeName(cfg),
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: data})
	})

	// 8. API Ring Simulate Removal
	mux.HandleFunc("/api/ring/simulate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Member string `json:"member"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		cfg, _ := config.LoadConfig(getConfigPath())
		topo, _ := getRingTopology(cfg)

		impact, err := topo.SimulateRemoval(req.Member)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: impact})
	})

	// 8b. API Ring Remove Member (POST /api/ring/remove)
	mux.HandleFunc("/api/ring/remove", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Member string `json:"member"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Member) == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome membro obbligatorio"})
			return
		}
		req.Member = strings.TrimSpace(req.Member)

		cfg, _ := config.LoadConfig(getConfigPath())
		localID := getLocalNodeName(cfg)
		if req.Member == localID {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Impossibile rimuovere il nodo locale dal Ring"})
			return
		}

		topo, _ := getRingTopology(cfg)
		if _, exists := topo.Members[req.Member]; !exists {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: fmt.Sprintf("Membro '%s' non presente nel Ring", req.Member)})
			return
		}

		topo.RemoveMember(req.Member)
		if err := topo.Save("ring.yaml"); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore salvataggio ring.yaml: " + err.Error()})
			return
		}

		fmt.Printf("[RING] Membro rimosso dal Ring: '%s'\n", req.Member)
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Membro '%s' rimosso con successo dal Ring", req.Member),
		})
	})

	// 9. API Update Rollback Simulation
	mux.HandleFunc("/api/update/simulate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Module string `json:"module"`
			Tag    string `json:"tag"`
			Fail   bool   `json:"fail"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		cfg, err := config.LoadConfig(getConfigPath())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore caricamento config: " + err.Error()})
			return
		}
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore apertura state.db: " + err.Error()})
			return
		}
		defer st.Close()

		u := updater.NewUpdater("out_quadlet")
		report, err := u.SimulateUpdate(req.Module, req.Tag, req.Fail, cfg, st)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: report})
	})

	// 10. API Test Helper
	mux.HandleFunc("/api/test-helper", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		conn, err := net.Dial("unix", "/run/allod/helper.sock")
		if err != nil {
			conn, err = net.Dial("unix", "allod-helper.sock")
			if err != nil {
				w.WriteHeader(500)
				msg := "Impossibile contattare allod-helperd (è avviato?)"
				if os.IsPermission(err) || strings.Contains(strings.ToLower(err.Error()), "permission denied") {
					msg = "Permesso negato (EACCES): l'utente del pannello non appartiene al gruppo 'allod'. Esegui: sudo usermod -aG allod $USER"
				}
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: msg})
				return
			}
		}
		defer conn.Close()

		reqBody := `{"action": "shares.apply", "plan": true, "args": {"name": "video", "path": "/data/video"}}`
		conn.Write([]byte(reqBody + "\n"))
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))

		var respBuf bytes.Buffer
		io.Copy(&respBuf, conn)

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   fmt.Sprintf("Risposta dall'helper root: %s", respBuf.String()),
		})
	})

	// --- NetBird Management API & Vault Provisioning Helpers ---
	getNetBirdMgmtURL := func(st *state.Store) string {
		url, _ := st.GetMeta("netbird_mgmt_url")
		if strings.TrimSpace(url) == "" {
			return "https://api.netbird.io"
		}
		return strings.TrimRight(strings.TrimSpace(url), "/")
	}

	testNetBirdToken := func(token, mgmtURL string) (map[string]interface{}, error) {
		client := &http.Client{Timeout: 8 * time.Second}
		req, err := http.NewRequest("GET", mgmtURL+"/api/users", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Token "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, fmt.Errorf("Token NetBird non valido o permessi insufficienti (HTTP %d)", resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("Errore API NetBird (HTTP %d): %s", resp.StatusCode, string(body))
		}

		var users []map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&users)

		accountEmail := "Amministratore"
		if len(users) > 0 {
			if email, ok := users[0]["email"].(string); ok && email != "" {
				accountEmail = email
			} else if name, ok := users[0]["name"].(string); ok && name != "" {
				accountEmail = name
			}
		}

		return map[string]interface{}{
			"valid":         true,
			"users_count":   len(users),
			"primary_email": accountEmail,
			"mgmt_url":      mgmtURL,
		}, nil
	}

	createNetBirdSetupKey := func(token, mgmtURL, keyName string) (string, error) {
		client := &http.Client{Timeout: 10 * time.Second}
		payload := map[string]interface{}{
			"name":        keyName,
			"type":        "one-off",
			"expires_in":  86400, // 24 ore
			"usage_limit": 1,     // monouso per singolo nodo vault
			"ephemeral":   false,
		}
		bodyBytes, _ := json.Marshal(payload)

		req, err := http.NewRequest("POST", mgmtURL+"/api/setup-keys", bytes.NewReader(bodyBytes))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Token "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("Errore creazione Setup Key su NetBird (HTTP %d): %s", resp.StatusCode, string(body))
		}

		var resData map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&resData); err != nil {
			return "", err
		}

		key, ok := resData["key"].(string)
		if !ok || key == "" {
			return "", fmt.Errorf("Chiave non trovata nella risposta NetBird")
		}
		return key, nil
	}

	generateCloudInit := func(vaultName, setupKey, peerIP, announceToken string, quotaGB int) string {
		return fmt.Sprintf(`#cloud-config
hostname: %s
manage_etc_hosts: true

package_update: true
packages:
  - curl
  - tar

write_files:
  - path: /etc/systemd/system/allod-vault-bootstrap.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Allod Vault Bootstrap
      After=network-online.target
      Wants=network-online.target

      [Service]
      Type=oneshot
      RemainAfterExit=yes
      ExecStart=/usr/local/bin/bootstrap-vault.sh

      [Install]
      WantedBy=multi-user.target

  - path: /usr/local/bin/bootstrap-vault.sh
    permissions: '0755'
    content: |
      #!/bin/bash
      set -e
      curl -fsSL https://pkgs.netbird.io/install.sh | sh
      netbird up --setup-key "%s"
      sleep 6
      NETBIRD_IP=""
      for i in {1..20}; do
        NETBIRD_IP=$(ip -4 addr show wt0 2>/dev/null | grep -oP '(?<=inet\s)\d+(\.\d+){3}' | head -n1 || true)
        if [ -n "$NETBIRD_IP" ]; then break; fi
        sleep 1
      done
      if [ -z "$NETBIRD_IP" ]; then
        echo "[!] Impossibile acquisire IP NetBird su wt0. Abort."
        exit 1
      fi
      ARCH=$(uname -m)
      if [ "$ARCH" = "x86_64" ]; then R_ARCH="amd64"; elif [ "$ARCH" = "aarch64" ]; then R_ARCH="arm64"; else R_ARCH="amd64"; fi
      curl -fsSL "https://github.com/restic/rest-server/releases/download/v0.12.1/rest-server_0.12.1_linux_${R_ARCH}.tar.gz" | tar -xz -C /tmp
      mv /tmp/rest-server_0.12.1_linux_${R_ARCH}/rest-server /usr/local/bin/rest-server
      chmod +x /usr/local/bin/rest-server
      mkdir -p /vault/data
      chmod 750 /vault/data

      cat << EOF > /etc/systemd/system/allod-vault.service
      [Unit]
      Description=Allod Standalone Vault (Append-Only Restic Receiver)
      After=network-online.target netbird.service
      Wants=network-online.target netbird.service

      [Service]
      Type=simple
      ExecStart=/usr/local/bin/rest-server --append-only --no-auth --listen ${NETBIRD_IP}:8000 --path /vault/data
      Restart=always
      RestartSec=5
      LimitNOFILE=65536

      [Install]
      WantedBy=multi-user.target
      EOF

      systemctl daemon-reload
      systemctl enable --now allod-vault.service

      if [ -n "%s" ] && [ -n "$NETBIRD_IP" ]; then
        curl -s -X POST "http://%s:8080/api/ring/announce" \
          -H "Content-Type: application/json" \
          -H "Authorization: Bearer %s" \
          -d '{"name":"%s","address":"'$NETBIRD_IP'","quota_gb":%d,"token":"%s"}' || true
      fi

runcmd:
  - systemctl daemon-reload
  - systemctl enable --now allod-vault-bootstrap.service
`, vaultName, setupKey, peerIP, peerIP, announceToken, vaultName, quotaGB, announceToken)
	}

	generateDockerCompose := func(setupKey string) string {
		return fmt.Sprintf(`services:
  netbird:
    image: docker.io/netbirdio/netbird:0.79.0
    container_name: allod-vault-network
    restart: unless-stopped
    environment:
      - NB_SETUP_KEY=%s
    cap_add:
      - NET_ADMIN
      - SYS_ADMIN
    devices:
      - /dev/net/tun:/dev/net/tun
    volumes:
      - ./netbird-data:/var/lib/netbird

  vault:
    image: docker.io/restic/rest-server:0.12.1
    container_name: allod-vault-storage
    restart: unless-stopped
    network_mode: "service:netbird"
    command: ["--append-only", "--no-auth", "--path", "/data"]
    volumes:
      - ./vault-data:/data
    depends_on:
      - netbird
`, setupKey)
	}

	// 11. API Settings NetBird Management API
	mux.HandleFunc("/api/settings/netbird-api", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		switch r.Method {
		case http.MethodGet:
			token, _ := st.GetMeta("netbird_api_token")
			mgmtURL := getNetBirdMgmtURL(st)
			token = strings.TrimSpace(token)
			isConfigured := token != ""
			masked := ""
			if isConfigured {
				if len(token) > 8 {
					masked = token[:4] + "..." + token[len(token)-4:]
				} else {
					masked = "****"
				}
			}
			json.NewEncoder(w).Encode(PanelResponse{
				Status: "ok",
				Data: map[string]interface{}{
					"configured":   isConfigured,
					"masked_token": masked,
					"mgmt_url":     mgmtURL,
				},
			})

		case http.MethodPost:
			var req struct {
				Token   string `json:"token"`
				MgmtURL string `json:"mgmt_url"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
				return
			}
			token := strings.TrimSpace(req.Token)
			mgmtURL := strings.TrimSpace(req.MgmtURL)
			if mgmtURL == "" {
				mgmtURL = "https://api.netbird.io"
			}
			if token != "" {
				_ = st.SetMeta("netbird_api_token", token)
			}
			_ = st.SetMeta("netbird_mgmt_url", mgmtURL)

			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: "Impostazioni NetBird API salvate con successo.",
			})

		case http.MethodDelete:
			_ = st.SetMeta("netbird_api_token", "")
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: "Token NetBird API rimosso con successo.",
			})

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	// 12. API Test NetBird Token
	mux.HandleFunc("/api/settings/netbird-api/test", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Token   string `json:"token"`
			MgmtURL string `json:"mgmt_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		token := strings.TrimSpace(req.Token)
		if token == "" {
			token, _ = st.GetMeta("netbird_api_token")
			token = strings.TrimSpace(token)
		}
		if token == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nessun token fornito o salvato da testare"})
			return
		}

		mgmtURL := strings.TrimSpace(req.MgmtURL)
		if mgmtURL == "" {
			mgmtURL = getNetBirdMgmtURL(st)
		}

		testRes, err := testNetBirdToken(token, mgmtURL)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Test connessione fallito: " + err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Connessione NetBird API verificata con successo!",
			Data:    testRes,
		})
	})

	// 13. API Vault Artifacts Generator (Two-Way Design)
	mux.HandleFunc("/api/vault/generate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name           string `json:"name"`
			QuotaGB        int    `json:"quota_gb"`
			ManualSetupKey string `json:"manual_setup_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Richiesta JSON non valida: " + err.Error()})
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" {
			req.Name = "allod-vault-remote"
		}
		if !validVaultNameRegex.MatchString(req.Name) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome vault non valido (solo lettere, numeri, trattini e underscore, max 64 caratteri)"})
			return
		}
		if req.QuotaGB <= 0 {
			req.QuotaGB = 500
		}
		if req.QuotaGB > 100000 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Quota massima consentita: 100000 GB"})
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore state.db: " + err.Error()})
			return
		}
		defer st.Close()

		setupKey := strings.TrimSpace(req.ManualSetupKey)
		if setupKey != "" && !validNetBirdSetupKeyRegex.MatchString(setupKey) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Setup Key NetBird non valida (solo lettere, numeri, '-' e '_')"})
			return
		}
		autoGenerated := false

		if setupKey == "" {
			// Prova via NetBird Management API se configurata
			apiToken, _ := st.GetMeta("netbird_api_token")
			apiToken = strings.TrimSpace(apiToken)
			if apiToken != "" {
				mgmtURL := getNetBirdMgmtURL(st)
				genKey, err := createNetBirdSetupKey(apiToken, mgmtURL, "allod-vault-"+req.Name)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Impossibile generare la Setup Key via API NetBird: " + err.Error()})
					return
				}
				setupKey = genKey
				autoGenerated = true
			}
		}

		if setupKey == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Nessuna Setup Key fornita e nessun Token API NetBird configurato. Inserisci manualmente la chiave o configura l'integrazione API.",
			})
			return
		}

		primaryMeshIP := getPrimaryMeshIP()
		primaryMeshIPv6 := getLocalNetBirdIPv6()

		// Target URL host for downloading installer inside mesh: support IPv6 bracket formatting
		downloadHost := primaryMeshIP
		if downloadHost == "" {
			downloadHost = fmt.Sprintf("[%s]", primaryMeshIPv6)
		}

		peerHost := primaryMeshIP
		if peerHost == "" {
			peerHost = primaryMeshIPv6
		}

		announceToken, errAnn := globalRingAnnounceTokens.Generate(24 * time.Hour)
		if errAnn != nil {
			announceToken = ""
		}

		// Two-phase bootstrap: install NetBird & join mesh FIRST, THEN fetch install.sh and configure vault
		scriptCommand := fmt.Sprintf("curl -fsSL https://pkgs.netbird.io/install.sh | sudo bash && sudo netbird up --setup-key \"%s\" && until ip addr show wt0 2>/dev/null | grep -q \"inet \"; do sleep 1; done && sleep 2 && curl -fsSL --retry 10 --retry-delay 2 --retry-connrefused \"http://%s:8080/api/vault/install.sh\" | sudo bash -s -- --name \"%s\" --key \"%s\" --quota \"%dG\" --peer \"%s\" --token \"%s\"",
			setupKey, downloadHost, req.Name, setupKey, req.QuotaGB, peerHost, announceToken)

		scriptCommandAlreadyMesh := fmt.Sprintf("curl -fsSL \"http://%s:8080/api/vault/install.sh\" | sudo bash -s -- --name \"%s\" --key \"%s\" --quota \"%dG\" --peer \"%s\" --token \"%s\"",
			downloadHost, req.Name, setupKey, req.QuotaGB, peerHost, announceToken)

		cloudInitData := generateCloudInit(req.Name, setupKey, primaryMeshIP, announceToken, req.QuotaGB)
		dockerComposeData := generateDockerCompose(setupKey)

		data := map[string]interface{}{
			"name":            req.Name,
			"quota_gb":        req.QuotaGB,
			"setup_key":       setupKey,
			"announce_token":  announceToken,
			"auto_generated":  autoGenerated,
			"primary_mesh_ip":         primaryMeshIP,
			"primary_mesh_ipv6":       primaryMeshIPv6,
			"script_command":          scriptCommand,
			"script_command_mesh_only": scriptCommandAlreadyMesh,
			"cli_update_oneliner":     fmt.Sprintf("curl -fsSL \"http://%s:8080/api/vault/update-cli.sh\" | sudo bash", downloadHost),
			"cloud_init":              cloudInitData,
			"docker_compose":          dockerComposeData,
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: data})
	})

	// 14. API Download Vault Installer Script (GET /api/vault/install.sh)
	mux.HandleFunc("/api/vault/install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		scriptBytes, err := os.ReadFile("scripts/install-vault.sh")
		if err == nil {
			w.Write(scriptBytes)
			return
		}
		// Fallback se il file non è reperibile su disco locale
		fmt.Fprintf(w, "#!/bin/bash\necho 'Script install-vault.sh non reperibile su disco.'\nexit 1\n")
	})

	// 14b. API Download Vault Update CLI One-Liner Script (GET /api/vault/update-cli.sh)
	mux.HandleFunc("/api/vault/update-cli.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")

		// Always use the WireGuard Mesh IP for remote VMs, never LAN or mDNS names
		meshIP := getPrimaryMeshIP()
		primaryHost := meshIP + ":8080"
		// If request came over WireGuard mesh IP, preserve exact validated host:port
		if validVaultMeshHostRegex.MatchString(r.Host) {
			primaryHost = r.Host
		}

		scriptBytes, err := os.ReadFile("scripts/update-vault-cli.sh")
		var scriptStr string
		if err == nil {
			scriptStr = string(scriptBytes)
		} else {
			scriptStr = embeddedUpdateVaultCLIScript
		}

		scriptStr = strings.ReplaceAll(scriptStr, "{{PRIMARY_HOST}}", primaryHost)
		w.Write([]byte(scriptStr))
	})

	// 14c. API Download Vault CLI Executable Script (GET /api/vault/cli.sh & /api/vault/allod-vault)
	vaultCliHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		scriptBytes, err := os.ReadFile("scripts/allod-vault")
		if err == nil {
			w.Write(scriptBytes)
			return
		}
		w.Write([]byte(embeddedAllodVaultCLIScript))
	}
	mux.HandleFunc("/api/vault/cli.sh", vaultCliHandler)
	mux.HandleFunc("/api/vault/allod-vault", vaultCliHandler)

	// 15. API Ring Announce (POST /api/ring/announce)
	mux.HandleFunc("/api/ring/announce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name    string `json:"name"`
			Address string `json:"address"`
			QuotaGB int    `json:"quota_gb"`
			Token   string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload JSON non valido: " + err.Error()})
			return
		}

		authorized := false
		st, err := state.Open(dbPath)
		if err == nil {
			if admToken := panel.GetSessionToken(r, panel.AdminCookieName); admToken != "" {
				if sess, errGet := st.GetSession(admToken); errGet == nil && sess != nil && sess.UserType == "admin" {
					authorized = true
				}
			}
			st.Close()
		}

		if !authorized {
			tokenCandidate := extractRingAnnounceToken(r)
			if tokenCandidate == "" {
				tokenCandidate = strings.TrimSpace(req.Token)
			}
			if tokenCandidate != "" && globalRingAnnounceTokens.ValidateAndConsume(tokenCandidate) {
				authorized = true
			}
		}

		if !authorized {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Accesso negato: richiesta autenticazione admin o token di annuncio monouso valido",
			})
			return
		}

		req.Name = strings.TrimSpace(req.Name)
		req.Address = strings.TrimSpace(req.Address)
		if req.Name == "" || req.Address == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome e Indirizzo del vault sono obbligatori"})
			return
		}
		if !validVaultNameRegex.MatchString(req.Name) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Nome vault non valido (deve contenere solo caratteri alfanumerici, trattini o underscore, max 64 caratteri)"})
			return
		}
		if !isValidVaultAddress(req.Address) {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Indirizzo vault non valido (deve essere un IP o un hostname valido)"})
			return
		}
		if req.QuotaGB <= 0 || req.QuotaGB > 100000 {
			req.QuotaGB = 500
		}

		cfg, _ := config.LoadConfig(getConfigPath())
		topo, _ := getRingTopology(cfg)

		topo.AddMember(&ring.Member{
			ID:       req.Name,
			Address:  req.Address,
			QuotaGB:  req.QuotaGB,
			Datasets: []ring.Dataset{},
		})

		if err := topo.Save("ring.yaml"); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore salvataggio ring.yaml: " + err.Error()})
			return
		}

		fmt.Printf("[RING] Nuovo Vault annunciato e registrato: '%s' (IP: %s, Quota: %d GB)\n", req.Name, req.Address, req.QuotaGB)
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Vault '%s' (%s, %d GB) registrato con successo nel Ring!", req.Name, req.Address, req.QuotaGB),
		})
	})

	// 16. API Backup Dataset Granular Selector (GET /api/backup/datasets)
	mux.HandleFunc("/api/backup/datasets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}
		defer st.Close()

		selPathsJSON, _ := st.GetMeta("backup_selected_paths")
		var savedPaths []string
		selectedMap := make(map[string]bool)
		hasSavedSelection := false
		if selPathsJSON != "" {
			if err := json.Unmarshal([]byte(selPathsJSON), &savedPaths); err == nil && len(savedPaths) > 0 {
				hasSavedSelection = true
				for _, p := range savedPaths {
					selectedMap[p] = true
				}
			}
		}

		quotaStr, _ := st.GetMeta("backup_remote_quota_gb")
		remoteQuotaGB, _ := strconv.Atoi(quotaStr)
		if remoteQuotaGB <= 0 {
			cfg, _ := config.LoadConfig(getConfigPath())
			topo, _ := getRingTopology(cfg)
			localID := getLocalNodeName(cfg)
			if topo != nil {
				for id, m := range topo.Members {
					if id != localID && m.QuotaGB > 0 {
						remoteQuotaGB = m.QuotaGB
						break
					}
				}
			}
			if remoteQuotaGB <= 0 {
				remoteQuotaGB = 500
			}
		}

		storageRoot := getStorageRoot()
		validUsers := getValidFamilyUsernames(st)

		var tree []*ring.DatasetItem
		var activePaths []string
		var fc *ring.ForecastReport

		// 1. Try privileged helper first for 100% root access, permission healing and bypass of ACL restrictions
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		output, errHelper := client.ScanDatasets(storageRoot, validUsers, savedPaths, remoteQuotaGB)
		if errHelper == nil && output != "" {
			var helperRes struct {
				StorageRoot   string               `json:"storage_root"`
				Tree          []*ring.DatasetItem  `json:"tree"`
				SelectedPaths []string             `json:"selected_paths"`
				Forecast      *ring.ForecastReport `json:"forecast"`
			}
			if errU := json.Unmarshal([]byte(output), &helperRes); errU == nil && len(helperRes.Tree) > 0 {
				tree = helperRes.Tree
				activePaths = helperRes.SelectedPaths
				fc = helperRes.Forecast
			}
		} else if errHelper != nil {
			fmt.Printf("[DATASETS] Helper ScanDatasets fallback: %v\n", errHelper)
		}

		// 2. Fallback to unprivileged local calculation if helper is unavailable
		if tree == nil {
			tree = ring.ScanDatasetTree(storageRoot, validUsers, selectedMap)
			var collectSelected func(items []*ring.DatasetItem)
			collectSelected = func(items []*ring.DatasetItem) {
				for _, it := range items {
					if it.Selected {
						activePaths = append(activePaths, it.Path)
					}
					if len(it.Children) > 0 {
						collectSelected(it.Children)
					}
				}
			}
			collectSelected(tree)
			fc = ring.CalculateForecast(activePaths, remoteQuotaGB)
		}

		sentinelCfg, _ := st.GetSentinelConfig()
		tgConfigured := sentinelCfg != nil && sentinelCfg.TelegramBotToken != "" && sentinelCfg.TelegramChatID != ""
		lastYellowStr, _ := st.GetMeta("last_telegram_quota_yellow")
		lastRedStr, _ := st.GetMeta("last_telegram_quota_red")
		lastYellow, _ := strconv.ParseInt(lastYellowStr, 10, 64)
		lastRed, _ := strconv.ParseInt(lastRedStr, 10, 64)

		respData := map[string]interface{}{
			"storage_root":         storageRoot,
			"tree":                 tree,
			"selected_paths":       activePaths,
			"has_saved_selection":  hasSavedSelection,
			"remote_quota_gb":      remoteQuotaGB,
			"forecast":             fc,
			"telegram_configured":  tgConfigured,
			"last_telegram_yellow": lastYellow,
			"last_telegram_red":    lastRed,
			"helper_active":        (errHelper == nil),
		}

		json.NewEncoder(w).Encode(PanelResponse{Status: "ok", Data: respData})
	})

	// 17. API Backup Dataset Save Selection (POST /api/backup/datasets/save)
	mux.HandleFunc("/api/backup/datasets/save", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Paths         []string `json:"paths"`
			RemoteQuotaGB int      `json:"remote_quota_gb"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Payload non valido: " + err.Error()})
			return
		}

		if req.RemoteQuotaGB <= 0 {
			req.RemoteQuotaGB = 500
		}

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}
		defer st.Close()

		pathsData, _ := json.Marshal(req.Paths)
		_ = st.SetMeta("backup_selected_paths", string(pathsData))
		_ = st.SetMeta("backup_remote_quota_gb", fmt.Sprintf("%d", req.RemoteQuotaGB))

		cfg, _ := config.LoadConfig(getConfigPath())
		localID := getLocalNodeName(cfg)

		if _, err := os.Stat("ring.yaml"); err == nil {
			topo, _ := getRingTopology(cfg)
			if topo != nil {
				// 1. Update datasets on local primary node
				if localMember, exists := topo.Members[localID]; exists && localMember != nil {
					var ringDatasets []ring.Dataset
					for _, p := range req.Paths {
						base := filepath.Base(p)
						sizeGB := int((ring.FastDirSize(p) + (1024*1024*1024 - 1)) / (1024 * 1024 * 1024))
						if sizeGB <= 0 {
							sizeGB = 1
						}
						ringDatasets = append(ringDatasets, ring.Dataset{
							ID:       base,
							SizeGB:   sizeGB,
							Critical: true,
						})
					}
					localMember.Datasets = ringDatasets
				}
				// 2. Update remote vault quota if provided
				if req.RemoteQuotaGB > 0 {
					for id, m := range topo.Members {
						if id != localID && m != nil {
							m.QuotaGB = req.RemoteQuotaGB
						}
					}
				}
				_ = topo.Save("ring.yaml")
			}
		}

		fc := ring.CalculateForecast(req.Paths, req.RemoteQuotaGB)

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Selezione dataset e quota di backup salvate con successo!",
			Data:    fc,
		})
	})

	// 18. API Backup Capacity Alert Check / Test (POST /api/backup/forecast/check-alert)
	mux.HandleFunc("/api/backup/forecast/check-alert", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			ForceTest bool `json:"force_test"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		st, err := state.Open(dbPath)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}
		defer st.Close()

		sentinelCfg, err := st.GetSentinelConfig()
		if err != nil || sentinelCfg == nil || sentinelCfg.TelegramBotToken == "" || sentinelCfg.TelegramChatID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "error",
				Message: "Telegram non è configurato. Inserisci Bot Token e Chat ID nella scheda 'Watch Sentinel' prima di attivare le notifiche.",
			})
			return
		}

		selPathsJSON, _ := st.GetMeta("backup_selected_paths")
		var selectedPaths []string
		if selPathsJSON != "" {
			_ = json.Unmarshal([]byte(selPathsJSON), &selectedPaths)
		}
		if len(selectedPaths) == 0 {
			validUsers := getValidFamilyUsernames(st)
			items := ring.ScanDatasetTree(getStorageRoot(), validUsers, nil)
			var collect func(its []*ring.DatasetItem)
			collect = func(its []*ring.DatasetItem) {
				for _, it := range its {
					if it.Selected {
						selectedPaths = append(selectedPaths, it.Path)
					}
					if len(it.Children) > 0 {
						collect(it.Children)
					}
				}
			}
			collect(items)
		}

		quotaStr, _ := st.GetMeta("backup_remote_quota_gb")
		quotaGB, _ := strconv.Atoi(quotaStr)
		if quotaGB <= 0 {
			quotaGB = 500
		}

		lastYellowStr, _ := st.GetMeta("last_telegram_quota_yellow")
		lastRedStr, _ := st.GetMeta("last_telegram_quota_red")
		lastYellow, _ := strconv.ParseInt(lastYellowStr, 10, 64)
		lastRed, _ := strconv.ParseInt(lastRedStr, 10, 64)

		fc := ring.CalculateForecast(selectedPaths, quotaGB)

		if req.ForceTest {
			testMsg := fmt.Sprintf(`🧪 <b>[Allod Ring] TEST Notifica Quota di Backup</b>

📊 <b>Spazio Selezionato:</b> %s
📦 <b>Quota Remota:</b> %s (%.1f%% usato)
⏳ <b>Autonomia Prevista (Runway):</b> %s
📈 <b>Crescita Annua Stimata:</b> %s
🔮 <b>Tra 1 Anno:</b> %s | <b>Tra 5 Anni:</b> %s
🚦 <b>Stato Quota:</b> %s

✅ Il bot Telegram è configurato correttamente. Riceverai avvisi automatici mensili (giallo: >=80%% o &lt;=6 mesi) e settimanali (rosso: >=90%% o &lt;=1 mese).`,
				fc.CurrentSizeFormatted,
				fc.RemoteQuotaFormatted,
				fc.QuotaUsedPercent,
				fc.RunwayFormatted,
				fc.AnnualGrowthFormatted,
				fc.Forecast1YearFormatted,
				fc.Forecast5YearFormatted,
				strings.ToUpper(fc.QuotaStatus),
			)

			if sErr := ring.SendTelegramMessage(sentinelCfg.TelegramBotToken, sentinelCfg.TelegramChatID, testMsg); sErr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: "Errore invio messaggio Telegram: " + sErr.Error(),
				})
				return
			}

			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: "Messaggio di test inviato con successo sul tuo canale Telegram!",
				Data:    fc,
			})
			return
		}

		newYellow, newRed, alertSent, sErr := ring.CheckTelegramQuotaAlert(fc, sentinelCfg.TelegramBotToken, sentinelCfg.TelegramChatID, lastYellow, lastRed)
		if sErr != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Errore invio notifica: " + sErr.Error()})
			return
		}

		if alertSent != "" {
			if newYellow != lastYellow {
				_ = st.SetMeta("last_telegram_quota_yellow", fmt.Sprintf("%d", newYellow))
			}
			if newRed != lastRed {
				_ = st.SetMeta("last_telegram_quota_red", fmt.Sprintf("%d", newRed))
			}
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: fmt.Sprintf("Allerta quota (%s) inviata a Telegram con successo!", alertSent),
				Data:    fc,
			})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: fmt.Sprintf("Nessun alert inviato: quota normale (%s, %.1f%%) o notifica già recapitata nell'intervallo di sicurezza.", fc.QuotaStatus, fc.QuotaUsedPercent),
			Data:    fc,
		})
	})

	// 19. API Backup Live Status & Remote Snapshots (GET /api/backup/status)
	mux.HandleFunc("/api/backup/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		status, err := globalBackupEngine.GetStatus(ctx)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		primaryMeshIP := getPrimaryMeshIP()
		status.PrimaryMeshIP = primaryMeshIP
		status.CLIUpdateOneliner = fmt.Sprintf("curl -fsSL \"http://%s:8080/api/vault/update-cli.sh\" | sudo bash", primaryMeshIP)

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   status,
		})
	})

	// 20. API Trigger Immediate Backup (POST /api/backup/run)
	mux.HandleFunc("/api/backup/run", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		// Asynchronously run backup in background
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			if err := globalBackupEngine.Run(bgCtx, nil); err != nil {
				fmt.Printf("[BACKUP] Errore esecuzione backup: %v\n", err)
			}
		}()

		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "ok",
			Message: "Processo di backup cifrato avviato verso il vault remoto.",
		})
	})

	// 21. API Backup Diagnostics & Execution Logs (GET /api/backup/logs)
	mux.HandleFunc("/api/backup/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		diag, err := globalBackupEngine.GetDiagnostics(ctx)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: err.Error()})
			return
		}

		json.NewEncoder(w).Encode(PanelResponse{
			Status: "ok",
			Data:   diag,
		})
	})

	// 22. API Install Restic Client via Root Helper / Apt (POST /api/backup/install-restic)
	mux.HandleFunc("/api/backup/install-restic", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		// 1. Try via privileged allod-helperd
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		resp, err := client.Execute("backup.install_restic", map[string]interface{}{}, false)
		if err == nil && resp.Ok {
			json.NewEncoder(w).Encode(PanelResponse{
				Status:  "ok",
				Message: "Client restic installato con successo sul sistema tramite allod-helperd!",
			})
			return
		}

		// If helper is unavailable or outdated, report clean message without failing on non-interactive sudo
		var helperErr string
		if err != nil {
			helperErr = fmt.Sprintf("allod-helperd non raggiungibile (%v)", err)
		} else if resp.Error != "" {
			helperErr = fmt.Sprintf("allod-helperd: %s", resp.Error)
		} else {
			helperErr = "allod-helperd ha rifiutato l'operazione"
		}

		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(PanelResponse{
			Status:  "error",
			Message: fmt.Sprintf("Installazione automatica non disponibile (%s). Il pannello opera in modalità sicura rootless: esegui da terminale SSH su questo server:\n\nsudo apt update && sudo apt install -y restic", helperErr),
		})
	})

	adminProtectedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; object-src 'none'; base-uri 'self'")

		path := r.URL.Path
		if strings.HasPrefix(path, "/api/") && path != "/api/speedtest/upload" {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}

		// CSRF defense: enforce Origin/Referer check on mutating API requests
		if strings.HasPrefix(path, "/api/") && path != "/api/speedtest/upload" {
			if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPatch {
				isTokenAnnounce := false
				if path == "/api/ring/announce" {
					tok := extractRingAnnounceToken(r)
					if tok != "" && globalRingAnnounceTokens.Peek(tok) {
						isTokenAnnounce = true
					}
				}
				if !isTokenAnnounce && !panel.CheckSameOrigin(r) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					json.NewEncoder(w).Encode(PanelResponse{
						Status:  "error",
						Message: "CSRF check failed: invalid or missing Origin/Referer header",
					})
					return
				}
			}
		}

		// Whitelist public static, health prober and auth/portal routes
		if path == "/login" || path == "/setup" || path == "/portal" || path == "/welcome" ||
			path == "/api/health" ||
			path == "/api/watch/install.sh" ||
			path == "/api/watch/binary" ||
			path == "/api/vault/install.sh" ||
			path == "/api/vault/update-cli.sh" ||
			path == "/api/vault/cli.sh" ||
			path == "/api/vault/allod-vault" ||
			path == "/api/ring/announce" ||
			strings.HasPrefix(path, "/api/pki/") ||
			strings.HasPrefix(path, "/api/auth/") ||
			strings.HasPrefix(path, "/api/portal/") ||
			strings.HasPrefix(path, "/assets/") ||
			path == "/style.css" || path == "/app.js" || path == "/i18n.js" ||
			path == "/favicon.ico" || path == "/favicon.png" || path == "/apple-touch-icon.png" || path == "/favicon-192.png" {
			mux.ServeHTTP(w, r)
			return
		}

		// Root and index.html: require admin authentication
		if path == "/" || path == "/index.html" {
			st, err := state.Open(dbPath)
			if err != nil {
				http.Error(w, "Database error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			defer st.Close()

			hasAdmin, _ := st.HasAdminAuth()
			if !hasAdmin {
				http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
				return
			}
			token := panel.GetSessionToken(r, panel.AdminCookieName)
			sess, _ := st.GetSession(token)
			if sess == nil || sess.UserType != "admin" {
				http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
				return
			}
			mux.ServeHTTP(w, r)
			return
		}

		// All other API endpoints (/api/*) require active admin authentication
		if strings.HasPrefix(path, "/api/") {
			st, err := state.Open(dbPath)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(PanelResponse{Status: "error", Message: "Database error: " + err.Error()})
				return
			}
			defer st.Close()

			hasAdmin, _ := st.HasAdminAuth()
			if !hasAdmin {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: "Primo setup richiesto: configura la password amministratore su /login",
				})
				return
			}

			token := panel.GetSessionToken(r, panel.AdminCookieName)
			sess, _ := st.GetSession(token)
			if sess == nil || sess.UserType != "admin" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(PanelResponse{
					Status:  "error",
					Message: "Autenticazione amministratore richiesta",
				})
				return
			}
		}

		mux.ServeHTTP(w, r)
	})

	server := &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		Handler:      adminProtectedHandler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  30 * time.Second,
	}

	// Background startup synchronization of all family members to ensure Linux users exist
	go func() {
		time.Sleep(1 * time.Second)
		if st, err := state.Open(dbPath); err == nil {
			defer st.Close()
			if members, err := st.ListFamilyMembers(); err == nil {
				c := helper.Client{SocketPath: "/run/allod/helper.sock"}
				for _, m := range members {
					_ = ensureSystemUser(&c, m.Username)
				}
			}
		}
	}()

	// Background Heartbeat Pusher for external sentinel watchdog
	go startHeartbeatPusher(dbPath)

	// Background Hardware & System Metrics Collector (1m interval, 30d auto-prune)
	go startMetricsCollector(dbPath)

	// Background Quota Alert Watcher (12h interval, Yellow monthly, Red weekly)
	go startBackupQuotaWatcher(dbPath)

	rawListener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Errore listener porta %d: %v\n", port, err)
		os.Exit(1)
	}
	defer rawListener.Close()

	panelListener := &panelDemuxListener{
		underlying: rawListener,
		tlsConfig:  pkiMgr.GetTLSConfig(),
	}

	fmt.Printf("[SERVER] Dashboard pronta su http://127.0.0.1:%d e https://127.0.0.1:%d (TLS 1.3 Sovrano)\n", port, port)
	if err := server.Serve(panelListener); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Errore server: %v\n", err)
		os.Exit(1)
	}
}

type panelDemuxListener struct {
	underlying net.Listener
	tlsConfig  *tls.Config

	once      sync.Once
	ready     chan net.Conn
	done      chan struct{}
	acceptErr error
}

func (l *panelDemuxListener) start() {
	l.ready = make(chan net.Conn)
	l.done = make(chan struct{})
	sem := make(chan struct{}, 256)
	go func() {
		defer close(l.done)
		for {
			conn, err := l.underlying.Accept()
			if err != nil {
				l.acceptErr = err
				return
			}
			select {
			case sem <- struct{}{}:
			default:
				_ = conn.Close() // too many connections waiting for their first byte
				continue
			}
			go func() {
				defer func() { <-sem }()
				l.sniff(conn)
			}()
		}
	}()
}

// sniff peeks the first byte of one connection without blocking the accept loop.
func (l *panelDemuxListener) sniff(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var firstByte [1]byte
	n, err := conn.Read(firstByte[:])
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil || n == 0 {
		_ = conn.Close()
		return
	}
	var out net.Conn = &panelPrefixConn{Conn: conn, prefix: firstByte[:]}
	if firstByte[0] == 0x16 {
		out = tls.Server(out, l.tlsConfig)
	}
	select {
	case l.ready <- out:
	case <-l.done:
		_ = conn.Close()
	}
}

func (l *panelDemuxListener) Accept() (net.Conn, error) {
	l.once.Do(l.start)
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.done:
		return nil, l.acceptErr
	}
}

func (l *panelDemuxListener) Close() error   { return l.underlying.Close() }
func (l *panelDemuxListener) Addr() net.Addr { return l.underlying.Addr() }

type panelPrefixConn struct {
	net.Conn
	prefix []byte
}

func (c *panelPrefixConn) Read(b []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(b, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

func checkHelperConnectivity() (connected bool, permissionDenied bool) {
	conn, err := net.DialTimeout("unix", "/run/allod/helper.sock", 200*time.Millisecond)
	if err == nil {
		conn.Close()
		return true, false
	}
	if os.IsPermission(err) || strings.Contains(strings.ToLower(err.Error()), "permission denied") {
		return false, true
	}
	if _, statErr := os.Stat("/run/allod/helper.sock"); statErr != nil {
		if os.IsPermission(statErr) || strings.Contains(strings.ToLower(statErr.Error()), "permission denied") {
			return false, true
		}
	}

	conn, err = net.DialTimeout("unix", "allod-helper.sock", 200*time.Millisecond)
	if err == nil {
		conn.Close()
		return true, false
	}
	if os.IsPermission(err) || strings.Contains(strings.ToLower(err.Error()), "permission denied") {
		return false, true
	}

	return false, false
}

// startHeartbeatPusher periodically pushes node vitals to the external sentinel VPS in Push mode.
func startHeartbeatPusher(dbPath string) {
	time.Sleep(5 * time.Second)
	client := &http.Client{Timeout: 10 * time.Second}

	for {
		interval := 60
		func() {
			st, err := state.Open(dbPath)
			if err != nil {
				return
			}
			defer st.Close()

			cfg, err := st.GetSentinelConfig()
			if err != nil || cfg == nil {
				return
			}

			if cfg.PushIntervalSeconds >= 10 {
				interval = cfg.PushIntervalSeconds
			}

			mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
			if mode == "poller" || mode == "mesh" {
				return
			}

			vpsHost := strings.TrimSpace(cfg.VPSHost)
			if vpsHost == "" {
				return
			}

			port := cfg.VPSPort
			if port <= 0 {
				port = 8443
			}

			endpoint := buildPushEndpoint(vpsHost, port)

			payload := buildNodeHealthPayload()
			data, err := json.Marshal(payload)
			if err != nil {
				return
			}

			req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(data))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/json")
			if cfg.SecretToken != "" {
				req.Header.Set("X-Allod-Token", cfg.SecretToken)
			}

			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()

		time.Sleep(time.Duration(interval) * time.Second)
	}
}

// startMetricsCollector periodically collects hardware vitals and disk usage into state.db metrics_history.
func startMetricsCollector(dbPath string) {
	time.Sleep(3 * time.Second) // Let server settle
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	// Initial immediate sample
	collectSample := func() {
		vitals := preflight.GetServerVitals()
		ram := preflight.GetRealRAMStats()
		totBytes, usedBytes, _ := preflight.GetDiskUsage("/mnt/allod-storage")
		topProc := preflight.GetTopProcessSummary()

		st, err := state.Open(dbPath)
		if err != nil {
			return
		}
		defer st.Close()

		sample := &state.SystemMetricRecord{
			Timestamp:         time.Now().Unix(),
			CPUTempC:          vitals.CPUTempC,
			CPUUsagePct:       vitals.CPUUsagePercent,
			RAMUsedMB:         int64(ram.UsedMB),
			RAMTotalMB:        int64(ram.TotalMB),
			StorageUsedBytes:  usedBytes,
			StorageTotalBytes: totBytes,
			TopProcess:        topProc,
		}
		_ = st.RecordSystemMetric(sample)
	}

	collectSample()

	pruneCounter := 0
	for range ticker.C {
		collectSample()
		pruneCounter++
		if pruneCounter >= 60 { // Prune once per hour
			pruneCounter = 0
			if st, err := state.Open(dbPath); err == nil {
				_ = st.PruneMetricsHistory(30)
				_ = st.CleanupExpiredSessions()
				st.Close()
			}
		}
	}
}

// startBackupQuotaWatcher periodically checks backup capacity runway and triggers
// Telegram alerts if quota is approaching saturation (Yellow monthly, Red weekly).
func startBackupQuotaWatcher(dbPath string) {
	time.Sleep(30 * time.Second) // Let server settle
	ticker := time.NewTicker(12 * time.Hour)
	defer ticker.Stop()

	runCheck := func() {
		st, err := state.Open(dbPath)
		if err != nil {
			return
		}
		defer st.Close()

		sentinelCfg, err := st.GetSentinelConfig()
		if err != nil || sentinelCfg == nil || sentinelCfg.TelegramBotToken == "" || sentinelCfg.TelegramChatID == "" {
			return
		}

		selPathsJSON, _ := st.GetMeta("backup_selected_paths")
		var selectedPaths []string
		if selPathsJSON != "" {
			_ = json.Unmarshal([]byte(selPathsJSON), &selectedPaths)
		}
		if len(selectedPaths) == 0 {
			validUsers := getValidFamilyUsernames(st)
			items := ring.ScanDatasetTree(getStorageRoot(), validUsers, nil)
			var collect func(its []*ring.DatasetItem)
			collect = func(its []*ring.DatasetItem) {
				for _, it := range its {
					if it.Selected {
						selectedPaths = append(selectedPaths, it.Path)
					}
					if len(it.Children) > 0 {
						collect(it.Children)
					}
				}
			}
			collect(items)
		}
		if len(selectedPaths) == 0 {
			return
		}

		quotaStr, _ := st.GetMeta("backup_remote_quota_gb")
		quotaGB, _ := strconv.Atoi(quotaStr)
		if quotaGB <= 0 {
			quotaGB = 500
		}

		lastYellowStr, _ := st.GetMeta("last_telegram_quota_yellow")
		lastRedStr, _ := st.GetMeta("last_telegram_quota_red")
		lastYellow, _ := strconv.ParseInt(lastYellowStr, 10, 64)
		lastRed, _ := strconv.ParseInt(lastRedStr, 10, 64)

		var fc *ring.ForecastReport
		client := helper.Client{SocketPath: "/run/allod/helper.sock"}
		validUsers := getValidFamilyUsernames(st)
		if output, errH := client.ScanDatasets(getStorageRoot(), validUsers, selectedPaths, quotaGB); errH == nil && output != "" {
			var helperRes struct {
				Forecast *ring.ForecastReport `json:"forecast"`
			}
			if errU := json.Unmarshal([]byte(output), &helperRes); errU == nil && helperRes.Forecast != nil {
				fc = helperRes.Forecast
			}
		}
		if fc == nil {
			fc = ring.CalculateForecast(selectedPaths, quotaGB)
		}
		newYellow, newRed, alertSent, err := ring.CheckTelegramQuotaAlert(fc, sentinelCfg.TelegramBotToken, sentinelCfg.TelegramChatID, lastYellow, lastRed)
		if err != nil {
			fmt.Printf("[RING-ALERT] Errore invio notifica quota Telegram: %v\n", err)
			return
		}
		if alertSent != "" {
			fmt.Printf("[RING-ALERT] Notifica quota inviata con successo (%s): Quota %s / %s (%.1f%%), Runway: %s\n",
				alertSent, fc.CurrentSizeFormatted, fc.RemoteQuotaFormatted, fc.QuotaUsedPercent, fc.RunwayFormatted)
			if newYellow != lastYellow {
				_ = st.SetMeta("last_telegram_quota_yellow", fmt.Sprintf("%d", newYellow))
			}
			if newRed != lastRed {
				_ = st.SetMeta("last_telegram_quota_red", fmt.Sprintf("%d", newRed))
			}
		}
	}

	runCheck()
	for range ticker.C {
		runCheck()
	}
}

