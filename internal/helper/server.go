package helper

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/asfaltobollente/allod/internal/ring"
	"github.com/google/uuid"
)

// AllowedActions is the single source of truth for the actions supported by the root helper.
var AllowedActions = []string{
	"shares.apply",
	"shares.bind_photos",
	"shares.set_password",
	"shares.verify_password",
	"shares.user_del",
	"users.create",
	"users.passwd",
	"users.delete",
	"smart.read",
	"service.restart",
	"storage.init",
	"storage.prepare_module",
	"storage.diagnostics",
	"storage.scan_datasets",
	"network.netbird_status",
	"network.netbird_cli",
	"network.netbird_up",
	"network.netbird_down",
	"network.install_native",
	"network.server_up",
	"network.server_down",
	"network.server_status",
	"network.zeroconfig_status",
	"network.zeroconfig_setup",
	"containers.prune",
	"backup.install_restic",
}

// AllowedServiceUnits defines systemd service units allowed to be restarted via service.restart.
var AllowedServiceUnits = []string{
	"allod-helperd",
	"allod-panel",
	"smbd",
	"nmbd",
	"smb",
	"avahi-daemon",
	"wsdd",
	"systemd-resolved",
	"network",
	"network-netbird",
	"netbird",
	"cloud",
	"cloud-postgres",
	"photos",
	"photos-postgres",
	"photos-valkey",
	"media",
	"backup",
	"storage",
	"odysseus",
	"odysseus-chroma",
	"odysseus-searxng",
	"ai-workspace",
	"ai-workspace-llama-swap",
	"passwords",
	"passwords-server",
	"search",
	"search-searxng",
	"search-valkey",
	"nftables",
}

func isAllowedAction(action string) bool {
	for _, a := range AllowedActions {
		if a == action {
			return true
		}
	}
	return false
}

func isAllowedServiceUnit(unit string) bool {
	clean := strings.TrimSuffix(unit, ".service")
	for _, u := range AllowedServiceUnits {
		if u == unit || u == clean {
			return true
		}
	}
	return false
}

func isReservedShareName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "global", "homes", "printers", "netlogon", "sysvol", "ipc$", "print$":
		return true
	default:
		return false
	}
}

func isReservedAccountName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "root", "daemon", "bin", "sys", "nobody", "www-data", "sshd", "public", "photos", "media", "shares", "global", "homes", "printers":
		return true
	default:
		return false
	}
}

func isSystemAccountIn(passwdContent, name string) bool {
	target := strings.TrimSpace(name)
	if target == "" {
		return false
	}
	for _, line := range strings.Split(passwdContent, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		if strings.EqualFold(parts[0], target) {
			uid, err := strconv.Atoi(strings.TrimSpace(parts[2]))
			if err == nil && uid < 1000 {
				return true
			}
		}
	}
	return false
}

func isSystemAccount(name string) bool {
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return false
	}
	return isSystemAccountIn(string(data), name)
}

func isFamilyAccountIn(passwdContent, name string) bool {
	target := strings.TrimSpace(name)
	if target == "" {
		return false
	}
	for _, line := range strings.Split(passwdContent, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 7 {
			continue
		}
		if parts[0] == target {
			uid, err := strconv.Atoi(strings.TrimSpace(parts[2]))
			if err != nil || uid < 1000 {
				return false
			}
			shell := strings.TrimSpace(parts[6])
			return strings.HasSuffix(shell, "nologin") || strings.HasSuffix(shell, "false")
		}
	}
	return false
}

// RemoveSambaSection removes the [section] block from an smb.conf string, leaving
// everything else untouched. Never removes [global].
func RemoveSambaSection(content, section string) string {
	target := strings.TrimSpace(section)
	if target == "" || strings.EqualFold(target, "global") {
		return content
	}
	lines := strings.Split(content, "\n")
	var out []string
	inTarget := false
	removed := false
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			secName := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if strings.EqualFold(secName, target) {
				inTarget = true
				removed = true
				continue
			}
			inTarget = false
		}
		if inTarget {
			continue
		}
		out = append(out, l)
	}
	if !removed {
		return content
	}
	return strings.Join(out, "\n")
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	f, err := os.CreateTemp(dir, base+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	cleanup = false
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

var safePathRegex = regexp.MustCompile(`^/[A-Za-z0-9._+@/-]+$`)
var windowsSafePathRegex = regexp.MustCompile(`^(?:[A-Za-z]:)?[/\\][A-Za-z0-9._+@/\\:-]+$`)

func isAllowedPath(p string) bool {
	if runtime.GOOS == "windows" {
		if !windowsSafePathRegex.MatchString(p) {
			return false
		}
	} else if !safePathRegex.MatchString(p) {
		return false
	}
	clean := filepath.Clean(p)
	if strings.Contains(clean, "..") {
		return false
	}

	slashClean := filepath.ToSlash(clean)
	// Explicitly reject system directories
	if slashClean == "/usr/local/bin" || slashClean == "/bin" || slashClean == "/usr/bin" ||
		slashClean == "/sbin" || slashClean == "/usr/sbin" || slashClean == "/etc" ||
		slashClean == "/root" || slashClean == "/var" || slashClean == "/tmp" {
		return false
	}

	// Resolve symlinks if path exists, or evaluate parent if path does not exist yet
	evalPath := clean
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		evalPath = realPath
	} else {
		parent := filepath.Dir(clean)
		if realParent, err := filepath.EvalSymlinks(parent); err == nil {
			evalPath = filepath.Join(realParent, filepath.Base(clean))
		}
	}

	normClean := filepath.ToSlash(evalPath)

	allowedRoots := []string{
		"/mnt/allod-storage",
		"/data",
	}
	if envStorage := os.Getenv("ALLOD_STORAGE_DIR"); envStorage != "" {
		allowedRoots = append(allowedRoots, filepath.ToSlash(filepath.Clean(envStorage)))
	}

	for _, root := range allowedRoots {
		if root == "" {
			continue
		}
		if normClean == root || strings.HasPrefix(normClean, root+"/") {
			return true
		}
	}
	return false
}

func hashArgs(args map[string]interface{}) string {
	if len(args) == 0 {
		return "none"
	}
	data, err := json.Marshal(args)
	if err != nil {
		return "err"
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:8])
}

var validNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var validUnitRegex = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
var uuidRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(u string) bool {
	if !uuidRegex.MatchString(u) {
		return false
	}
	_, err := uuid.Parse(u)
	return err == nil
}

var validHostnameRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var validDomainLabelRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
var validSetupKeyRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

func isValidDomainOrURL(val string) bool {
	if val == "" || len(val) > 255 {
		return false
	}
	if strings.ContainsAny(val, " \t\r\n\"'`\\#%&{}<>,;^~") {
		return false
	}
	if strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
		u, err := url.Parse(val)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
		host := u.Hostname()
		if net.ParseIP(host) != nil {
			return true
		}
		labels := strings.Split(host, ".")
		for _, l := range labels {
			if !validDomainLabelRegex.MatchString(l) {
				return false
			}
		}
		return true
	}

	host := val
	if h, _, err := net.SplitHostPort(val); err == nil {
		host = h
	}
	if net.ParseIP(host) != nil {
		return true
	}
	labels := strings.Split(host, ".")
	for _, l := range labels {
		if !validDomainLabelRegex.MatchString(l) {
			return false
		}
	}
	return true
}

func isValidManagementURL(val string) bool {
	if !strings.HasPrefix(val, "http://") && !strings.HasPrefix(val, "https://") {
		return false
	}
	return isValidDomainOrURL(val)
}

func isAllodUser(uidStr string) bool {
	u, err := user.LookupId(uidStr)
	if err != nil {
		return false
	}
	if u.Username == "allod" {
		return true
	}
	if envUser := os.Getenv("ALLOD_USER"); envUser != "" && u.Username == envUser {
		return true
	}
	grp, err := user.LookupGroup("allod")
	if err != nil {
		return false
	}
	gids, err := u.GroupIds()
	if err != nil {
		return false
	}
	for _, gid := range gids {
		if gid == grp.Gid {
			return true
		}
	}
	return false
}

func isAuthorizedCaller(gids []string, allodGid string) bool {
	if allodGid == "" {
		return false
	}
	for _, gid := range gids {
		if gid == allodGid {
			return true
		}
	}
	return false
}

func validDeviceRegex(dev string) bool {
	dev = strings.TrimSpace(dev)
	dev = strings.TrimPrefix(dev, "/dev/")
	dev = strings.TrimPrefix(dev, "disk/by-id/")
	return validNameRegex.MatchString(dev)
}

var nvmePartRegex = regexp.MustCompile(`^(nvme[0-9]+n[0-9]+|mmcblk[0-9]+|loop[0-9]+|nbd[0-9]+)p[0-9]+$`)
var sdPartRegex = regexp.MustCompile(`^([a-zA-Z]+)[0-9]+$`)

func getParentDiskName(devName string) string {
	clean := strings.TrimSpace(devName)
	clean = strings.TrimPrefix(clean, "/dev/")
	clean = strings.TrimPrefix(clean, "disk/by-id/")
	clean = filepath.Base(clean)

	if m := nvmePartRegex.FindStringSubmatch(clean); len(m) == 2 {
		return m[1]
	}
	if m := sdPartRegex.FindStringSubmatch(clean); len(m) == 2 {
		return m[1]
	}
	return clean
}

// isSystemOrMountedDisk checks if a target disk (or any of its partitions) backs critical
// system mount points (/, /boot, etc.) or is currently mounted anywhere on the host.
func isSystemOrMountedDisk(disk string, mountsContent string) (isBlocked bool, reason string) {
	if disk == "" {
		return false, ""
	}
	cleanDisk := strings.TrimSpace(disk)
	cleanDisk = strings.TrimPrefix(cleanDisk, "/dev/")
	cleanDisk = strings.TrimPrefix(cleanDisk, "disk/by-id/")
	cleanDisk = filepath.Base(cleanDisk)
	targetParent := getParentDiskName(cleanDisk)

	// If mountsContent is empty, try reading /proc/mounts (on Linux)
	if mountsContent == "" {
		if data, err := os.ReadFile("/proc/mounts"); err == nil {
			mountsContent = string(data)
		}
	}

	systemMounts := map[string]bool{
		"/":         true,
		"/boot":     true,
		"/boot/efi": true,
		"/usr":      true,
		"/var":      true,
		"/etc":      true,
	}

	if mountsContent != "" {
		lines := strings.Split(mountsContent, "\n")
		for _, l := range lines {
			fields := strings.Fields(l)
			if len(fields) < 2 {
				continue
			}
			devSpec := fields[0]
			mountPoint := fields[1]

			if !strings.HasPrefix(devSpec, "/dev/") && devSpec != "/dev/root" {
				continue
			}

			devBase := filepath.Base(devSpec)
			devParent := getParentDiskName(devBase)

			// Check if this mount belongs to the target disk or any of its partitions
			if devBase == cleanDisk || devParent == cleanDisk || devParent == targetParent || devBase == targetParent {
				if systemMounts[mountPoint] || strings.HasPrefix(mountPoint, "/boot/") {
					return true, fmt.Sprintf("device %s is part of system storage (mounted on %s)", disk, mountPoint)
				}
				return true, fmt.Sprintf("device %s has an active mount on %s", disk, mountPoint)
			}
		}
	}

	// Dynamic check via findmnt if running on live Linux host
	if runtime.GOOS == "linux" {
		for _, sysPath := range []string{"/", "/boot", "/boot/efi"} {
			if out, err := exec.Command("findmnt", "-n", "-o", "SOURCE", sysPath).Output(); err == nil {
				src := strings.TrimSpace(string(out))
				if src != "" {
					srcBase := filepath.Base(src)
					srcParent := getParentDiskName(srcBase)
					if srcBase == cleanDisk || srcParent == cleanDisk || srcParent == targetParent || srcBase == targetParent {
						return true, fmt.Sprintf("device %s backs %s (detected via findmnt)", disk, sysPath)
					}
				}
			}
		}

		// Dynamic check via lsblk if running on live Linux host
		devPath := disk
		if !strings.HasPrefix(devPath, "/dev/") {
			devPath = "/dev/" + devPath
		}
		if out, err := exec.Command("lsblk", "-no", "MOUNTPOINTS", devPath).Output(); err == nil {
			for _, m := range strings.Split(string(out), "\n") {
				m = strings.TrimSpace(m)
				if m != "" {
					return true, fmt.Sprintf("device %s has active partition mount on %s (detected via lsblk)", disk, m)
				}
			}
		}
	}

	return false, ""
}

// findExecutable locates an executable via PATH or fallback paths, returning "" if not found.
func findExecutable(name string, fallbacks ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, fb := range fallbacks {
		if fi, err := os.Stat(fb); err == nil && !fi.IsDir() {
			return fb
		}
	}
	return ""
}

func resolveExecutable(preferred string, fallbacks ...string) string {
	if p := findExecutable(preferred, fallbacks...); p != "" {
		return p
	}
	return preferred
}

// GetInterfaceIPv4 extracts the first non-loopback IPv4 address for a given network interface.
func GetInterfaceIPv4(ifaceName string) string {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	return ""
}

// GetInterfaceIPv6 extracts the first non-loopback global or ULA IPv6 address for a given network interface.
func GetInterfaceIPv6(ifaceName string) string {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() == nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			return ip.String()
		}
	}
	return ""
}

func addUserToAllodData(username string) {
	_ = exec.Command("groupadd", "-f", "allod-data").Run()
	usermodBin := resolveExecutable("usermod", "/usr/sbin/usermod", "/sbin/usermod", "/bin/usermod")
	_ = exec.Command(usermodBin, "-aG", "allod-data", username).Run()
}

func helperGroupMembersToDemote(passwdContent, groupContent string) []string {
	shells := make(map[string]string)
	for _, line := range strings.Split(passwdContent, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 7 {
			continue
		}
		shells[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[6])
	}

	var demote []string
	for _, line := range strings.Split(groupContent, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 4 || strings.TrimSpace(parts[0]) != "allod" {
			continue
		}
		for _, member := range strings.Split(parts[3], ",") {
			member = strings.TrimSpace(member)
			if member == "" {
				continue
			}
			shell, ok := shells[member]
			if !ok {
				continue
			}
			if strings.HasSuffix(shell, "nologin") || strings.HasSuffix(shell, "false") {
				demote = append(demote, member)
			}
		}
	}
	return demote
}

func demoteFamilyUsersFromHelperGroup() {
	passwdBytes, errP := os.ReadFile("/etc/passwd")
	if errP != nil {
		return
	}
	groupBytes, errG := os.ReadFile("/etc/group")
	if errG != nil {
		return
	}
	gpasswdBin := resolveExecutable("gpasswd", "/usr/bin/gpasswd", "/bin/gpasswd")
	for _, u := range helperGroupMembersToDemote(string(passwdBytes), string(groupBytes)) {
		if out, err := exec.Command(gpasswdBin, "-d", u, "allod").CombinedOutput(); err != nil {
			log.Printf("[SECURITY] Failed to demote %s from group 'allod': %v (%s)", u, err, strings.TrimSpace(string(out)))
		} else {
			log.Printf("[SECURITY] Demoted family/nologin user %q from helper group 'allod'", u)
		}
	}
}

func ensureLinuxUser(username string) error {
	if !validNameRegex.MatchString(username) {
		return fmt.Errorf("invalid username '%s'", username)
	}

	// 1. Check if user already exists in Linux (/etc/passwd)
	if passwdData, err := os.ReadFile("/etc/passwd"); err == nil {
		for _, line := range strings.Split(string(passwdData), "\n") {
			parts := strings.Split(line, ":")
			if len(parts) > 0 && parts[0] == username {
				addUserToAllodData(username)
				return nil // User already exists in OS!
			}
		}
	}
	idBin := resolveExecutable("id", "/usr/bin/id", "/bin/id")
	if err := exec.Command(idBin, "-u", username).Run(); err == nil {
		addUserToAllodData(username)
		return nil // User already exists in OS!
	}

	// 2. Resolve nologin shell
	nologinShell := "/usr/sbin/nologin"
	if _, err := os.Stat("/usr/sbin/nologin"); err != nil {
		if _, err := os.Stat("/sbin/nologin"); err == nil {
			nologinShell = "/sbin/nologin"
		} else {
			nologinShell = "/bin/false"
		}
	}

	// 3. Resolve useradd binary
	useraddBin := resolveExecutable("useradd", "/usr/sbin/useradd", "/sbin/useradd", "/bin/useradd")

	// Try standard headless NAS user creation (-M no home, -s nologin)
	cmd := exec.Command(useraddBin, "-M", "-s", nologinShell, username)
	out, err := cmd.CombinedOutput()
	if err == nil {
		addUserToAllodData(username)
		return nil
	}

	// 3b. Try useradd without creating a group of same name (-N)
	cmd1b := exec.Command(useraddBin, "-M", "-N", "-s", nologinShell, username)
	if _, err1b := cmd1b.CombinedOutput(); err1b == nil {
		addUserToAllodData(username)
		return nil
	}

	// 3c. Try useradd with existing group 'users'
	cmd1c := exec.Command(useraddBin, "-M", "-g", "users", "-s", nologinShell, username)
	if _, err1c := cmd1c.CombinedOutput(); err1c == nil {
		addUserToAllodData(username)
		return nil
	}

	// 4. Try with useradd -m
	cmd2 := exec.Command(useraddBin, "-m", username)
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil {
		addUserToAllodData(username)
		return nil
	}

	// 5. Try adduser (Debian/Ubuntu helper)
	adduserBin := resolveExecutable("adduser", "/usr/sbin/adduser", "/sbin/adduser")
	cmd3 := exec.Command(adduserBin, "--disabled-password", "--gecos", "", "--no-create-home", username)
	out3, err3 := cmd3.CombinedOutput()
	if err3 == nil {
		addUserToAllodData(username)
		return nil
	}

	// 6. Check if user exists despite any warnings/non-zero codes
	if errCheck := exec.Command(idBin, "-u", username).Run(); errCheck == nil {
		addUserToAllodData(username)
		return nil
	}

	// 7. Last-resort fallback when running as root: direct /etc/passwd and /etc/group entry
	if os.Geteuid() == 0 {
		if passwdData, errP := os.ReadFile("/etc/passwd"); errP == nil {
			sPasswd := string(passwdData)
			maxUID := 1000
			for _, line := range strings.Split(sPasswd, "\n") {
				fields := strings.Split(line, ":")
				if len(fields) >= 3 {
					if uid, errU := strconv.Atoi(fields[2]); errU == nil && uid >= 1000 && uid < 60000 {
						if uid > maxUID {
							maxUID = uid
						}
					}
				}
			}
			newUID := maxUID + 1
			homeDir := filepath.Join("/mnt/allod-storage/shares", username)
			entry := fmt.Sprintf("%s:x:%d:%d:%s:%s:%s\n", username, newUID, newUID, username, homeDir, nologinShell)
			if f, errA := os.OpenFile("/etc/passwd", os.O_APPEND|os.O_WRONLY, 0644); errA == nil {
				_, _ = f.WriteString(entry)
				f.Close()
			}
			groupEntry := fmt.Sprintf("%s:x:%d:\n", username, newUID)
			if fg, errG := os.OpenFile("/etc/group", os.O_APPEND|os.O_WRONLY, 0644); errG == nil {
				_, _ = fg.WriteString(groupEntry)
				fg.Close()
			}
			if shadow, errS := os.OpenFile("/etc/shadow", os.O_APPEND|os.O_WRONLY, 0640); errS == nil {
				_, _ = shadow.WriteString(fmt.Sprintf("%s:*:19000:0:99999:7:::\n", username))
				shadow.Close()
			}
			addUserToAllodData(username)
			return nil
		}
	}

	return fmt.Errorf("user creation failed: %v (%s) / %v (%s) / %v (%s)",
		err, strings.TrimSpace(string(out)),
		err2, strings.TrimSpace(string(out2)),
		err3, strings.TrimSpace(string(out3)))
}

type Request struct {
	Action    string                 `json:"action"`
	Plan      bool                   `json:"plan"`
	Args      map[string]interface{} `json:"args"`
	callerUID uint32
}

type Response struct {
	Ok      bool     `json:"ok"`
	Applied bool     `json:"applied"`
	Plan    []string `json:"plan,omitempty"`
	Output  string   `json:"output,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// PeerCredChecker determines if the caller of a connection is authorized.
type PeerCredChecker interface {
	CheckPeer(conn net.Conn) (uid uint32, allowed bool, err error)
}

type Server struct {
	SocketPath  string
	CredChecker PeerCredChecker
}

type Client struct {
	SocketPath string
}

func (c *Client) Execute(action string, args map[string]interface{}, plan bool) (Response, error) {
	sock := c.SocketPath
	if sock == "" {
		sock = "/run/allod/helper.sock"
	}

	conn, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		conn, err = net.DialTimeout("unix", "allod-helper.sock", 3*time.Second)
		if err != nil {
			return Response{Ok: false, Error: fmt.Sprintf("cannot connect to helper socket %s: %v", sock, err)}, err
		}
	}
	defer conn.Close()

	timeout := 15 * time.Second
	if action == "network.install_native" || action == "storage.init" {
		timeout = 60 * time.Second
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	req := Request{
		Action: action,
		Plan:   plan,
		Args:   args,
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{Ok: false, Error: err.Error()}, err
	}

	var res Response
	if err := json.NewDecoder(conn).Decode(&res); err != nil {
		return Response{Ok: false, Error: err.Error()}, err
	}

	return res, nil
}

func (s *Server) Start() error {
	os.Remove(s.SocketPath) // Pulizia vecchio socket

	// Ensure groups 'allod' and 'allod-data' exist if running as root on Linux
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		_ = exec.Command("groupadd", "-f", "allod").Run()
		_ = exec.Command("groupadd", "-f", "allod-data").Run()
		demoteFamilyUsersFromHelperGroup()
		AutoHealStoragePermissions()
		// Do not auto-add users to 'allod' group (group membership is an admin decision).
		// Log an advisory suggestion if an active logged-in user is not in the 'allod' group.
		if userDirs, err := filepath.Glob("/run/user/[0-9]*"); err == nil {
			for _, d := range userDirs {
				uidStr := filepath.Base(d)
				if uid, errU := strconv.Atoi(uidStr); errU == nil && uid >= 1000 {
					if u, errL := user.LookupId(uidStr); errL == nil {
						if !isAllodUser(uidStr) {
							log.Printf("[INFO] Active user %s (UID %s) is not in group 'allod'. To grant helper access, run: usermod -aG allod %s", u.Username, uidStr, u.Username)
						}
					}
				}
			}
		}
	}

	if dir := filepath.Dir(s.SocketPath); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0755)
		if runtime.GOOS == "linux" && os.Geteuid() == 0 {
			_ = exec.Command("chown", "root:allod", dir).Run()
			_ = os.Chmod(dir, 0755)
		}
	}

	l, err := net.Listen("unix", s.SocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on unix socket %s: %w", s.SocketPath, err)
	}
	defer l.Close()

	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		_ = exec.Command("chown", "root:allod", s.SocketPath).Run()
	}
	if err := os.Chmod(s.SocketPath, 0666); err != nil {
		log.Printf("Warning: failed to chmod 0666 on %s: %v", s.SocketPath, err)
	}
	fmt.Println("Ascolto su UNIX Socket:", s.SocketPath)

	for {
		conn, err := l.Accept()
		if err != nil {
			continue
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()

	checker := s.CredChecker
	if checker == nil {
		checker = defaultPeerCredCheckerInstance()
	}

	encoder := json.NewEncoder(conn)

	uid, allowed, credErr := checker.CheckPeer(conn)
	if credErr != nil || !allowed {
		log.Printf("[SECURITY] Rejected helper request: caller UID %d is not in group allod (error: %v)", uid, credErr)
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = encoder.Encode(Response{Ok: false, Error: "caller not in group allod"})
		return
	}

	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	decoder := json.NewDecoder(io.LimitReader(conn, 1<<20))

	var req Request
	if err := decoder.Decode(&req); err != nil {
		_ = encoder.Encode(Response{Ok: false, Error: "Invalid JSON format"})
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	req.callerUID = uid
	res := s.processRequest(req)
	argsHash := hashArgs(req.Args)
	log.Printf("[AUDIT] time=%s uid=%d action=%s args_hash=%s ok=%v applied=%v",
		time.Now().UTC().Format(time.RFC3339), uid, req.Action, argsHash, res.Ok, res.Applied)
	_ = encoder.Encode(res)
}

func (s *Server) processRequest(req Request) Response {
	if !isAllowedAction(req.Action) {
		return Response{Ok: false, Error: "Action not allowed: " + req.Action}
	}

	switch req.Action {
	case "shares.apply":
		name, _ := req.Args["name"].(string)
		if name == "" {
			name = "shares"
		} else if isReservedShareName(name) {
			return Response{Ok: false, Error: "Reserved share name"}
		} else if !validNameRegex.MatchString(name) {
			return Response{Ok: false, Error: "Invalid share 'name'"}
		}
		path, _ := req.Args["path"].(string)
		if path == "" {
			path = "/mnt/allod-storage/shares"
		}
		if !isAllowedPath(path) {
			return Response{Ok: false, Error: "Invalid 'path' (must be under /mnt/allod-storage without traversal)"}
		}
		path = filepath.Clean(path)

		enabled := true
		if en, ok := req.Args["enabled"].(bool); ok {
			enabled = en
		}

		plan := []string{
			fmt.Sprintf("mkdir -p %s && chmod 2770 %s", path, path),
			fmt.Sprintf("configure share [%s] at %s in /etc/samba/smb.conf", name, path),
			"systemctl restart smbd",
		}

		if !req.Plan {
			_ = exec.Command("groupadd", "-f", "allod-data").Run()

			if err := ensureShareApplyDirs(path); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Failed to prepare share directories: %v", err)}
			}

			pubPath := filepath.Join(path, "public")
			if strings.HasSuffix(filepath.ToSlash(path), "/public") {
				pubPath = path
			}

			smbConf := "/etc/samba/smb.conf"
			if content, err := os.ReadFile(smbConf); err == nil {
				sContent := string(content)
				if enabled {
					// Configure [public] share only when explicitly requested
					if (name == "public" || strings.HasSuffix(filepath.ToSlash(path), "/public")) && !strings.Contains(sContent, "[public]") {
						publicSnippet := fmt.Sprintf("\n[public]\n   comment = Cartella pubblica Allod (Jellyfin Media)\n   path = %s\n   browseable = yes\n   read only = no\n   guest ok = no\n   create mask = 0660\n   directory mask = 2770\n   force create mode = 0660\n   force directory mode = 2770\n   force group = allod-data\n   hide unreadable = yes\n", pubPath)
						sContent += publicSnippet
					}

					// Configure default share (e.g. [shares])
					shareTag := fmt.Sprintf("[%s]", name)
					if name != "public" && !strings.Contains(sContent, shareTag) {
						validUsersLine := ""
						if name == "shares" {
							validUsersLine = "   valid users = @allod\n"
						}
						shareSnippet := fmt.Sprintf("\n[%s]\n   path = %s\n   browseable = yes\n   read only = no\n   guest ok = no\n%s   create mask = 0660\n   directory mask = 2770\n   force create mode = 0660\n   force directory mode = 2770\n   force group = allod-data\n   hide unreadable = yes\n", name, path, validUsersLine)
						sContent += shareSnippet
					}

					sContent = PatchSambaConfig(sContent)
					if err := writeFileAtomic(smbConf, []byte(sContent), 0644); err != nil {
						return Response{Ok: false, Error: fmt.Sprintf("Failed to write smb.conf: %v", err)}
					}
					_ = exec.Command("systemctl", "restart", "smbd").Run()
				} else {
					_ = exec.Command("systemctl", "stop", "smbd").Run()
				}
			} else if !enabled {
				_ = exec.Command("systemctl", "stop", "smbd").Run()
			}
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "shares.bind_photos":
		enabled := true
		if en, ok := req.Args["enabled"].(bool); ok {
			enabled = en
		}

		targetUser, _ := req.Args["username"].(string)
		if targetUser != "" && !validNameRegex.MatchString(targetUser) {
			return Response{Ok: false, Error: "Invalid 'username' for bind_photos"}
		}
		storageRoot := getStorageBaseDir()
		basePhotosRoot := filepath.Join(storageRoot, "photos", "upload")
		baseShares := filepath.Join(storageRoot, "shares")

		var targets [][2]string // [source, target]

		if targetUser != "" && validNameRegex.MatchString(targetUser) {
			userSrc := findImmichPhotosSource(basePhotosRoot, targetUser)
			if userSrc == "" && enabled && !req.Plan {
				return Response{Ok: false, Error: fmt.Sprintf("Immich photo library not found for user %q (no matching user or ambiguous)", targetUser)}
			}
			userTgt := filepath.Join(baseShares, targetUser, "photos")
			targets = append(targets, [2]string{userSrc, userTgt})
		} else {
			// Shared / global photos library
			globalSrc := findImmichPhotosSource(basePhotosRoot, "")
			if globalSrc != "" || !enabled {
				targets = append(targets, [2]string{
					globalSrc,
					filepath.Join(baseShares, "photos"),
				})
			}
			// Per-user photo shares for every registered user directory in shares
			if entries, err := os.ReadDir(baseShares); err == nil {
				for _, e := range entries {
					if !e.IsDir() {
						continue
					}
					uName := e.Name()
					if uName == "public" || uName == "photos" || uName == "media" || uName == "lost+found" || strings.HasPrefix(uName, ".") {
						continue
					}
					if !validNameRegex.MatchString(uName) {
						continue
					}
					uSrc := findImmichPhotosSource(basePhotosRoot, uName)
					if uSrc == "" && enabled {
						continue
					}
					targets = append(targets, [2]string{
						uSrc,
						filepath.Join(baseShares, uName, "photos"),
					})
				}
			}
		}

		plan := []string{}
		for _, pair := range targets {
			plan = append(plan, fmt.Sprintf("bind mount %s to %s (enabled=%v)", pair[0], pair[1], enabled))
		}

		if !req.Plan {
			for _, pair := range targets {
				src := pair[0]
				tgt := pair[1]

				if src == "" && enabled {
					continue
				}

				if !isAllowedPath(tgt) || !strings.HasPrefix(filepath.ToSlash(filepath.Clean(tgt)), filepath.ToSlash(baseShares)+"/") {
					return Response{Ok: false, Error: fmt.Sprintf("Target path outside shares: %s", tgt)}
				}
				if enabled && (!isAllowedPath(src) || strings.Contains(src, "..")) {
					return Response{Ok: false, Error: fmt.Sprintf("Source path invalid: %s", src)}
				}

				if enabled {
					_ = os.MkdirAll(src, 0775)
					_ = os.MkdirAll(tgt, 0775)
					_ = exec.Command("chmod", "2775", src).Run()
					_ = exec.Command("chown", ":allod-data", src).Run()
					_ = exec.Command("chmod", "2775", tgt).Run()
					_ = exec.Command("chown", ":allod-data", tgt).Run()
					_ = exec.Command("umount", "-l", tgt).Run()
					cmd := exec.Command("mount", "--bind", src, tgt)
					if out, err := cmd.CombinedOutput(); err != nil {
						return Response{Ok: false, Error: fmt.Sprintf("mount --bind %s to %s failed: %v (%s)", src, tgt, err, strings.TrimSpace(string(out)))}
					}
					// Remount read-only to avoid broadening permissions and prevent modifications
					cmdRo := exec.Command("mount", "-o", "remount,ro,bind", tgt)
					if out, err := cmdRo.CombinedOutput(); err != nil {
						_ = exec.Command("umount", "-l", tgt).Run()
						return Response{Ok: false, Error: fmt.Sprintf("remount ro %s failed: %v (%s)", tgt, err, strings.TrimSpace(string(out)))}
					}
					updateFstabBindMount(src, tgt, true)
				} else {
					_ = exec.Command("umount", "-l", tgt).Run()
					_ = exec.Command("chmod", "0770", tgt).Run()
					updateFstabBindMount(src, tgt, false)
				}
			}
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "users.create":
		username, ok := req.Args["username"].(string)
		if !ok || !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid or missing 'username'"}
		}
		if isReservedAccountName(username) || isSystemAccount(username) {
			return Response{Ok: false, Error: "Username not allowed (reserved or system account)"}
		}
		if !req.Plan {
			if err := ensureLinuxUser(username); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Failed to create Linux user '%s': %v", username, err)}
			}
			if err := ensureUserShareDir(username); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Failed to prepare user share dir '%s': %v", username, err)}
			}
		}
		return Response{Ok: true, Applied: !req.Plan, Plan: []string{fmt.Sprintf("useradd -M -s /usr/sbin/nologin %s", username)}}

	case "users.passwd", "shares.set_password":
		username, ok := req.Args["username"].(string)
		if !ok || !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid or missing 'username'"}
		}
		if isReservedAccountName(username) || isSystemAccount(username) {
			return Response{Ok: false, Error: "Username not allowed (reserved or system account)"}
		}
		password, _ := req.Args["password"].(string)
		if password == "" {
			return Response{Ok: false, Error: "Password cannot be empty"}
		}

		plan := []string{fmt.Sprintf("smbpasswd -a -s %s", username)}

		if !req.Plan {
			// Auto-heal: Ensure Linux user exists in /etc/passwd first so smbpasswd can register them!
			if err := ensureLinuxUser(username); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Failed to ensure Linux user '%s': %v", username, err)}
			}

			smbpasswdBin := resolveExecutable("smbpasswd", "/usr/bin/smbpasswd", "/bin/smbpasswd")

			cmd := exec.Command(smbpasswdBin, "-a", "-s", username)
			cmd.Stdin = strings.NewReader(password + "\n" + password + "\n")
			if out, err := cmd.CombinedOutput(); err != nil {
				// If adding failed, try updating existing entry
				cmd2 := exec.Command(smbpasswdBin, "-s", username)
				cmd2.Stdin = strings.NewReader(password + "\n" + password + "\n")
				if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
					return Response{Ok: false, Error: fmt.Sprintf("smbpasswd error: %v (%s)", err, strings.TrimSpace(string(out)+"\n"+string(out2)))}
				}
			}
			_ = exec.Command(smbpasswdBin, "-e", username).Run()

			addUserToAllodData(username)

			if err := ensureUserShareDir(username); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Failed to prepare user share dir '%s': %v", username, err)}
			}
			userSharePath := filepath.Join("/mnt/allod-storage/shares", username)

			// Ensure private share configuration in /etc/samba/smb.conf
			smbConf := "/etc/samba/smb.conf"
			if content, err := os.ReadFile(smbConf); err == nil {
				sContent := string(content)
				userTag := fmt.Sprintf("[%s]", username)
				if !strings.Contains(sContent, userTag) {
					userSnippet := fmt.Sprintf("\n[%s]\n   comment = Cartella privata di %s\n   path = %s\n   browseable = yes\n   read only = no\n   guest ok = no\n   valid users = %s\n   create mask = 0660\n   directory mask = 0770\n   access based share enum = yes\n   hide unreadable = yes\n", username, username, userSharePath, username)
					sContent += userSnippet
				}
				sContent = PatchSambaConfig(sContent)
				if err := writeFileAtomic(smbConf, []byte(sContent), 0644); err != nil {
					return Response{Ok: false, Error: fmt.Sprintf("Failed to write smb.conf: %v", err)}
				}
			}

			systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
			_ = exec.Command(systemctlBin, "restart", "smbd").Run()
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "shares.verify_password":
		username, ok := req.Args["username"].(string)
		if !ok || !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid or missing 'username'"}
		}
		password, _ := req.Args["password"].(string)
		if password == "" {
			return Response{Ok: false, Error: "Password cannot be empty"}
		}

		plan := []string{fmt.Sprintf("pdbedit -u %s -w", username)}
		if !req.Plan {
			pdbeditBin := resolveExecutable("pdbedit", "/usr/bin/pdbedit", "/bin/pdbedit")
			cmd := exec.Command(pdbeditBin, "-u", username, "-w")
			out, err := cmd.CombinedOutput()
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("pdbedit error: %v (%s)", err, strings.TrimSpace(string(out)))}
			}

			// Format: username:uid:LM_hash:NT_hash:[flags]:LCT-...
			parts := strings.Split(strings.TrimSpace(string(out)), ":")
			if len(parts) >= 4 {
				ntHashStored := strings.ToUpper(strings.TrimSpace(parts[3]))
				calcHash := ComputeNTLMHash(password)
				if ntHashStored != "" && ntHashStored == calcHash {
					return Response{Ok: true, Applied: true, Plan: plan, Output: "valid"}
				}
			}
			return Response{Ok: true, Applied: true, Plan: plan, Output: "invalid"}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "shares.user_del":
		username, ok := req.Args["username"].(string)
		if !ok || !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid or missing 'username'"}
		}
		if isReservedAccountName(username) {
			return Response{Ok: false, Error: "Username not allowed (reserved account)"}
		}

		plan := []string{
			fmt.Sprintf("smbpasswd -x %s", username),
			fmt.Sprintf("remove [%s] from smb.conf", username),
			fmt.Sprintf("gpasswd -d %s allod-data", username),
			"systemctl restart smbd",
		}

		if !req.Plan {
			smbpasswdBin := resolveExecutable("smbpasswd", "/usr/bin/smbpasswd", "/bin/smbpasswd")
			if out, err := exec.Command(smbpasswdBin, "-x", username).CombinedOutput(); err != nil {
				outLower := strings.ToLower(string(out))
				if !strings.Contains(outLower, "failed to find entry") &&
					!strings.Contains(outLower, "does not exist") &&
					!strings.Contains(outLower, "not found") {
					return Response{Ok: false, Error: fmt.Sprintf("smbpasswd -x error: %v (%s)", err, strings.TrimSpace(string(out)))}
				}
			}

			smbConf := "/etc/samba/smb.conf"
			if content, err := os.ReadFile(smbConf); err == nil {
				updated := RemoveSambaSection(string(content), username)
				updated = PatchSambaConfig(updated)
				if err := writeFileAtomic(smbConf, []byte(updated), 0644); err != nil {
					return Response{Ok: false, Error: fmt.Sprintf("Failed to write smb.conf: %v", err)}
				}
			}

			gpasswdBin := resolveExecutable("gpasswd", "/usr/bin/gpasswd", "/bin/gpasswd")
			_ = exec.Command(gpasswdBin, "-d", username, "allod-data").Run()
			_ = exec.Command(gpasswdBin, "-d", username, "allod").Run()

			systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
			_ = exec.Command(systemctlBin, "restart", "smbd").Run()
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "users.delete":
		username, ok := req.Args["username"].(string)
		if !ok || !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid or missing 'username'"}
		}
		if isReservedAccountName(username) {
			return Response{Ok: false, Error: "Username not allowed (reserved account)"}
		}
		passwdBytes, errPasswd := os.ReadFile("/etc/passwd")
		if errPasswd != nil || !isFamilyAccountIn(string(passwdBytes), username) {
			return Response{Ok: false, Error: "refusing to delete a non-family account"}
		}

		plan := []string{fmt.Sprintf("userdel %s", username)}
		if !req.Plan {
			userdelBin := resolveExecutable("userdel", "/usr/sbin/userdel", "/sbin/userdel", "/bin/userdel")
			if out, err := exec.Command(userdelBin, username).CombinedOutput(); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("userdel error: %v (%s)", err, strings.TrimSpace(string(out)))}
			}
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "smart.read":
		disk, ok := req.Args["disk"].(string)
		if !ok || disk == "" || !validDeviceRegex(disk) {
			return Response{Ok: false, Error: "Invalid or missing 'disk' identifier"}
		}
		devPath := resolveDiskDevicePath(disk)
		smartctlBin := resolveExecutable("smartctl", "/usr/sbin/smartctl", "/sbin/smartctl", "/usr/bin/smartctl")
		plan := []string{fmt.Sprintf("%s -a -j %s", smartctlBin, devPath)}

		if req.Plan {
			return Response{Ok: true, Applied: false, Plan: plan}
		}

		report, err := ExecuteSmartRead(disk)
		if err != nil {
			return Response{Ok: false, Error: fmt.Sprintf("Error reading SMART data: %v", err)}
		}
		reportJSON, _ := json.Marshal(report)
		return Response{
			Ok:      true,
			Applied: true,
			Output:  string(reportJSON),
			Plan:    plan,
		}

	case "service.restart":
		unit, ok := req.Args["unit"].(string)
		if !ok || !validUnitRegex.MatchString(unit) || !isAllowedServiceUnit(unit) {
			return Response{Ok: false, Error: "Service unit not allowed or invalid: " + unit}
		}
		if !req.Plan {
			if unit == "allod-helperd" {
				systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
				go func() {
					time.Sleep(200 * time.Millisecond)
					_ = exec.Command(systemctlBin, "--no-block", "restart", "allod-helperd").Run()
				}()
				return Response{Ok: true, Applied: true, Plan: []string{"systemctl restart --no-block allod-helperd (queued)"}}
			}

			systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
			if unit == "wsdd" || unit == "wsdd.service" {
				_ = ensureWsddInstalledAndUnit()
				_ = AutoHealSambaConfig()
				_ = exec.Command(systemctlBin, "unmask", "nmbd").Run()
				_ = exec.Command(systemctlBin, "restart", "nmbd").Run()
			}
			_ = exec.Command(systemctlBin, "unmask", unit).Run()
			_ = exec.Command(systemctlBin, "reset-failed", unit).Run()
			outR, errR := exec.Command(systemctlBin, "restart", unit).CombinedOutput()
			if errR != nil {
				jOut, _ := exec.Command("journalctl", "-u", unit, "-n", "8", "--no-pager").CombinedOutput()
				return Response{
					Ok:    false,
					Error: fmt.Sprintf("Errore restart %s: %v (%s)\n%s", unit, errR, strings.TrimSpace(string(outR)), strings.TrimSpace(string(jOut))),
				}
			}
		}
		return Response{Ok: true, Applied: !req.Plan, Plan: []string{fmt.Sprintf("systemctl restart %s", unit)}}

	case "storage.init":
		var disks []string
		if dList, ok := req.Args["disks"].([]interface{}); ok {
			for _, d := range dList {
				s, ok := d.(string)
				if ok && validDeviceRegex(s) {
					disks = append(disks, s)
				} else {
					return Response{Ok: false, Error: fmt.Sprintf("Invalid disk identifier: %v", d)}
				}
			}
		} else if dStr, ok := req.Args["disks"].(string); ok {
			for _, s := range strings.Split(dStr, ",") {
				s = strings.TrimSpace(s)
				if s == "" {
					continue
				}
				if validDeviceRegex(s) {
					disks = append(disks, s)
				} else {
					return Response{Ok: false, Error: "Invalid disk identifier: " + s}
				}
			}
		}

		if len(disks) == 0 {
			return Response{Ok: false, Error: "Nessun disco valido specificato per storage.init"}
		}

		mode, _ := req.Args["mode"].(string)
		if mode == "" {
			mode = "raid1"
		} else if mode != "single" && mode != "raid1" {
			return Response{Ok: false, Error: "Invalid storage mode (must be 'single' or 'raid1')"}
		}

		mountPoint, _ := req.Args["mount"].(string)
		if mountPoint == "" {
			mountPoint = "/mnt/allod-storage"
		} else if !isAllowedPath(mountPoint) {
			return Response{Ok: false, Error: "Invalid mount path: " + mountPoint}
		}

		username, _ := req.Args["user"].(string)
		if username != "" && !validNameRegex.MatchString(username) {
			return Response{Ok: false, Error: "Invalid username: " + username}
		}
		if username == "" || username == "root" {
			if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" && sudoUser != "root" {
				username = sudoUser
			} else {
				if entries, err := os.ReadDir("/home"); err == nil {
					for _, e := range entries {
						if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
							username = e.Name()
							break
						}
					}
				}
			}
		}
		if username == "" {
			username = "root"
		}

		// Guard: Reject system disks (backing /, /boot, etc.) and currently mounted disks
		for _, d := range disks {
			if blocked, reason := isSystemOrMountedDisk(d, ""); blocked {
				return Response{Ok: false, Error: fmt.Sprintf("Cannot initialize storage on %s: %s", d, reason)}
			}
		}

		plan := []string{
			fmt.Sprintf("mkfs.btrfs -d %s -m %s -f %s", mode, mode, strings.Join(disks, " ")),
			fmt.Sprintf("mkdir -p %s", mountPoint),
			fmt.Sprintf("mount %s %s", disks[0], mountPoint),
			fmt.Sprintf("mkdir -p %s/{cloud,photos,shares,backup,media}", mountPoint),
			fmt.Sprintf("chmod 2775 %s", mountPoint),
			fmt.Sprintf("chown root:allod-data %s", mountPoint),
		}

		if !req.Plan {
			confirmWipe, _ := req.Args["confirm_wipe"].(bool)
			if !confirmWipe {
				return Response{Ok: false, Error: "Destructive operation requires 'confirm_wipe: true' argument"}
			}

			log.Printf("[AUDIT] [STORAGE] Executing storage.init (wipe and format) on devices: %v with mode %s at %s", disks, mode, mountPoint)

			for _, d := range disks {
				devPath := d
				if !strings.HasPrefix(devPath, "/dev/") {
					devPath = "/dev/" + devPath
				}
				_ = exec.Command("umount", devPath).Run()
			}

			args := []string{"-d", mode, "-m", mode, "-f"}
			for _, d := range disks {
				if !strings.HasPrefix(d, "/dev/") {
					d = "/dev/" + d
				}
				args = append(args, d)
			}
			if err := exec.Command("mkfs.btrfs", args...).Run(); err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore mkfs.btrfs: %v", err)}
			}
			_ = os.MkdirAll(mountPoint, 0770)
			firstDisk := disks[0]
			if !strings.HasPrefix(firstDisk, "/dev/") {
				firstDisk = "/dev/" + firstDisk
			}
			_ = exec.Command("mount", firstDisk, mountPoint).Run()

			// Ensure service group allod-data exists
			_ = exec.Command("groupadd", "-f", "allod-data").Run()

			subdirs := []string{
				"cloud", "cloud/html", "cloud/data", "cloud/postgres",
				"photos", "photos/upload", "photos/postgres", "photos/valkey",
				"shares", "shares/public",
				"backup", "backup/vault",
				"media", "media/data", "media/config",
			}
			for _, sub := range subdirs {
				p := filepath.Join(mountPoint, sub)
				_ = os.MkdirAll(p, 0770)
				mode := "2770"
				if sub == "shares" || sub == "shares/public" {
					mode = "2775"
				}
				_ = exec.Command("chmod", mode, p).Run()
				_ = exec.Command("chown", "root:allod-data", p).Run()
			}
			_ = exec.Command("chmod", "2775", mountPoint).Run()
			_ = exec.Command("chown", "root:allod-data", mountPoint).Run()
		}

		return Response{Ok: true, Applied: !req.Plan, Plan: plan}

	case "storage.prepare_module":
		modID, _ := req.Args["module"].(string)
		if modID == "" || !validNameRegex.MatchString(modID) {
			return Response{Ok: false, Error: "Missing or invalid 'module' argument"}
		}
		clean, _ := req.Args["clean"].(bool)
		if clean && (modID == "backup" || modID == "shares") && req.callerUID != 0 {
			return Response{Ok: false, Error: "purge of '" + modID + "' is only allowed from a root terminal: sudo allod purge " + modID}
		}
		storageRoot := getStorageBaseDir()
		ownerUser := defaultDataOwner()
		if req.callerUID != 0 {
			if u, err := user.LookupId(strconv.FormatUint(uint64(req.callerUID), 10)); err == nil && u.Username != "" {
				ownerUser = u.Username
			}
		}
		if err := PrepareModuleStorageAs(storageRoot, modID, clean, ownerUser); err != nil {
			return Response{Ok: false, Error: fmt.Sprintf("Failed to prepare storage for module %s: %v", modID, err)}
		}
		return Response{Ok: true, Applied: true, Output: fmt.Sprintf("Storage directories and permissions prepared for module %s", modID)}

	case "storage.diagnostics":
		mountPoint, _ := req.Args["mount"].(string)
		if mountPoint == "" {
			mountPoint = "/mnt/allod-storage"
		} else if !isAllowedPath(mountPoint) {
			return Response{Ok: false, Error: "Invalid mount path: " + mountPoint}
		}

		usageOut, _ := exec.Command("btrfs", "filesystem", "usage", mountPoint).CombinedOutput()
		statsOut, _ := exec.Command("btrfs", "device", "stats", mountPoint).CombinedOutput()
		dfOut, _ := exec.Command("btrfs", "filesystem", "df", mountPoint).CombinedOutput()

		smartReports := CollectStorageSmartReports(string(statsOut))

		type diagResult struct {
			Usage string         `json:"usage"`
			Stats string         `json:"stats"`
			Df    string         `json:"df"`
			Smart []*SmartReport `json:"smart,omitempty"`
		}
		raw, _ := json.Marshal(diagResult{
			Usage: string(usageOut),
			Stats: string(statsOut),
			Df:    string(dfOut),
			Smart: smartReports,
		})

		return Response{
			Ok:      true,
			Applied: true,
			Output:  string(raw),
			Plan: []string{
				fmt.Sprintf("btrfs filesystem usage %s", mountPoint),
				fmt.Sprintf("btrfs device stats %s", mountPoint),
			},
		}

	case "storage.scan_datasets":
		AutoHealStoragePermissions()

		storageRoot := getStorageBaseDir()
		if sRoot, ok := req.Args["storage_root"].(string); ok && sRoot != "" && isAllowedPath(sRoot) {
			storageRoot = sRoot
		}

		var validUsers []string
		if vu, ok := req.Args["valid_users"].([]interface{}); ok {
			for _, u := range vu {
				if s, okS := u.(string); okS {
					validUsers = append(validUsers, s)
				}
			}
		}

		selectedMap := make(map[string]bool)
		if sp, ok := req.Args["selected_paths"].([]interface{}); ok {
			for _, p := range sp {
				if s, okS := p.(string); okS {
					selectedMap[s] = true
				}
			}
		}

		remoteQuotaGB := 500
		if rq, ok := req.Args["remote_quota_gb"].(float64); ok && rq > 0 {
			remoteQuotaGB = int(rq)
		} else if rqInt, okI := req.Args["remote_quota_gb"].(int); okI && rqInt > 0 {
			remoteQuotaGB = rqInt
		}

		tree := ring.ScanDatasetTree(storageRoot, validUsers, selectedMap)

		var activePaths []string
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

		fc := ring.CalculateForecast(activePaths, remoteQuotaGB)

		resMap := map[string]interface{}{
			"storage_root":   storageRoot,
			"tree":           tree,
			"selected_paths": activePaths,
			"forecast":       fc,
		}
		resBytes, errM := json.Marshal(resMap)
		if errM != nil {
			return Response{Ok: false, Error: fmt.Sprintf("serialization error: %v", errM)}
		}

		return Response{
			Ok:      true,
			Applied: true,
			Output:  string(resBytes),
			Plan: []string{
				fmt.Sprintf("scan datasets at %s for %d users", storageRoot, len(validUsers)),
			},
		}

	case "network.netbird_status":
		if nbBin, err := exec.LookPath("netbird"); err == nil {
			fullCmd := []string{nbBin, "status", "--json"}
			plan := []string{strings.Join(fullCmd, " ")}
			if !req.Plan {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				out, err := exec.CommandContext(ctx, fullCmd[0], fullCmd[1:]...).CombinedOutput()
				cancel()
				strOut := strings.TrimSpace(string(out))
				if err == nil && len(strOut) > 0 {
					start := strings.Index(strOut, "{")
					end := strings.LastIndex(strOut, "}")
					if start >= 0 && end > start {
						return Response{Ok: true, Applied: true, Output: strOut[start : end+1], Plan: plan}
					}
				}
				return Response{Ok: false, Error: fmt.Sprintf("NetBird nativo non risponde allo status JSON: %s", strOut)}
			} else {
				return Response{Ok: true, Applied: false, Plan: plan}
			}
		}

		targetContainer, runuserPrefix, isRunning, exists := findNetBirdTarget()
		var fullCmd []string
		if len(runuserPrefix) > 0 {
			fullCmd = append(runuserPrefix, "podman", "exec", targetContainer, "netbird", "status", "--json")
		} else {
			fullCmd = []string{"podman", "exec", targetContainer, "netbird", "status", "--json"}
		}
		plan := []string{strings.Join(fullCmd, " ")}
		if !req.Plan {
			if !isRunning {
				if exists {
					var startCmd []string
					if len(runuserPrefix) > 0 {
						startCmd = append(runuserPrefix, "podman", "start", targetContainer)
					} else {
						startCmd = []string{"podman", "start", targetContainer}
					}
					ctxS, cancelS := context.WithTimeout(context.Background(), 4*time.Second)
					out, err := exec.CommandContext(ctxS, startCmd[0], startCmd[1:]...).CombinedOutput()
					cancelS()
					if err == nil {
						time.Sleep(1 * time.Second)
						isRunning = true
					} else {
						return Response{Ok: false, Error: fmt.Sprintf("Container NetBird (%s) è arrestato (tentativo avvio: %s). Clicca 'Avvia' nel modulo Rete per riavviarlo.", targetContainer, strings.TrimSpace(string(out)))}
					}
				} else {
					return Response{Ok: false, Error: "Container NetBird non configurato o non presente. Avvia il modulo network dal pannello."}
				}
			}

			ctxE, cancelE := context.WithTimeout(context.Background(), 4*time.Second)
			out, err := exec.CommandContext(ctxE, fullCmd[0], fullCmd[1:]...).CombinedOutput()
			cancelE()
			strOut := strings.TrimSpace(string(out))
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore status NetBird (%s): %v (%s)", targetContainer, err, strOut)}
			}
			start := strings.Index(strOut, "{")
			end := strings.LastIndex(strOut, "}")
			if start >= 0 && end > start {
				return Response{Ok: true, Applied: true, Output: strOut[start : end+1], Plan: plan}
			}
			return Response{Ok: false, Error: fmt.Sprintf("Errore status NetBird: %s", strOut)}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.netbird_cli":
		cmdType, _ := req.Args["command"].(string)
		nbBin, nbErr := exec.LookPath("netbird")
		isNative := (nbErr == nil)

		if cmdType == "logs" {
			// If native NetBird binary is installed on the host, prioritize journalctl logs
			if isNative {
				ctxJ, cancelJ := context.WithTimeout(context.Background(), 4*time.Second)
				outJ, errJ := exec.CommandContext(ctxJ, "journalctl", "-u", "netbird", "-n", "30", "--no-pager").CombinedOutput()
				cancelJ()
				strJ := strings.TrimSpace(string(outJ))
				if errJ == nil && len(strJ) > 0 && !strings.Contains(strJ, "No entries") {
					return Response{Ok: true, Applied: true, Output: strJ, Plan: []string{"journalctl -u netbird"}}
				}
			}

			targetContainer, runuserPrefix, isRunning, exists := findNetBirdTarget()
			if !exists {
				if isNative {
					ctxJ, cancelJ := context.WithTimeout(context.Background(), 4*time.Second)
					outJ, _ := exec.CommandContext(ctxJ, "journalctl", "-u", "netbird", "-n", "30", "--no-pager").CombinedOutput()
					cancelJ()
					return Response{Ok: true, Applied: true, Output: strings.TrimSpace(string(outJ)), Plan: []string{"journalctl -u netbird"}}
				}
				return Response{Ok: true, Applied: true, Output: "Nessun container o servizio NetBird trovato. Avvia il modulo Rete dal pannello.", Plan: nil}
			}
			var logCmd []string
			if len(runuserPrefix) > 0 {
				logCmd = append(runuserPrefix, "podman", "logs", "--tail", "30", targetContainer)
			} else {
				logCmd = []string{"podman", "logs", "--tail", "30", targetContainer}
			}
			plan := []string{strings.Join(logCmd, " ")}
			if !req.Plan {
				ctxL, cancelL := context.WithTimeout(context.Background(), 4*time.Second)
				out, err := exec.CommandContext(ctxL, logCmd[0], logCmd[1:]...).CombinedOutput()
				cancelL()
				strLogs := strings.TrimSpace(string(out))
				if !isRunning && strLogs != "" {
					strLogs = fmt.Sprintf("[ATTENZIONE: Il container %s è attualmente ARRESTATO]\n%s", targetContainer, strLogs)
				}
				if err == nil && len(strLogs) > 0 {
					return Response{Ok: true, Applied: true, Output: strLogs, Plan: plan}
				}
				return Response{Ok: true, Applied: true, Output: "In attesa di log da NetBird.", Plan: plan}
			}
			return Response{Ok: true, Applied: false, Plan: plan}
		}

		var args []string
		switch cmdType {
		case "status":
			args = []string{"status"}
		case "status_detail":
			args = []string{"status", "--detail"}
		default:
			args = []string{"status", "--json"}
		}

		if isNative {
			fullCmd := append([]string{nbBin}, args...)
			plan := []string{strings.Join(fullCmd, " ")}
			if !req.Plan {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				out, err := exec.CommandContext(ctx, fullCmd[0], fullCmd[1:]...).CombinedOutput()
				cancel()
				trimmed := strings.TrimSpace(string(out))
				if err == nil && len(trimmed) > 0 {
					return Response{Ok: true, Applied: true, Output: trimmed, Plan: plan}
				}
				// If status detail failed or daemon is stopped, query systemctl status netbird for actionable diagnostics
				ctxS, cancelS := context.WithTimeout(context.Background(), 3*time.Second)
				outS, _ := exec.CommandContext(ctxS, "systemctl", "status", "netbird").CombinedOutput()
				cancelS()
				sysStatus := strings.TrimSpace(string(outS))
				if len(sysStatus) > 0 {
					if len(trimmed) > 0 {
						return Response{Ok: true, Applied: true, Output: fmt.Sprintf("%s\n\n--- systemctl status netbird ---\n%s", trimmed, sysStatus), Plan: plan}
					}
					return Response{Ok: true, Applied: true, Output: sysStatus, Plan: plan}
				}
				if len(trimmed) > 0 {
					return Response{Ok: true, Applied: true, Output: trimmed, Plan: plan}
				}
				return Response{Ok: false, Error: "NetBird nativo non risponde alla CLI. Verifica lo stato con 'systemctl status netbird'."}
			} else {
				return Response{Ok: true, Applied: false, Plan: plan}
			}
		}

		targetContainer, runuserPrefix, isRunning, exists := findNetBirdTarget()
		var fullCmd []string
		if len(runuserPrefix) > 0 {
			fullCmd = append(runuserPrefix, "podman", "exec", targetContainer, "netbird")
			fullCmd = append(fullCmd, args...)
		} else {
			fullCmd = append([]string{"podman", "exec", targetContainer, "netbird"}, args...)
		}
		plan := []string{strings.Join(fullCmd, " ")}
		if !req.Plan {
			if !isRunning {
				if exists {
					return Response{Ok: false, Error: fmt.Sprintf("Il container %s è arrestato. Clicca su 'Avvia' nel modulo Rete per avviarlo.", targetContainer)}
				}
				return Response{Ok: false, Error: "Nessun container NetBird configurato. Clicca su 'Avvia' nel modulo Rete per configurare e avviare."}
			}

			ctxE, cancelE := context.WithTimeout(context.Background(), 4*time.Second)
			out, err := exec.CommandContext(ctxE, fullCmd[0], fullCmd[1:]...).CombinedOutput()
			cancelE()
			trimmed := strings.TrimSpace(string(out))
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore CLI NetBird (%s): %v (%s)", targetContainer, err, trimmed)}
			}
			return Response{Ok: true, Applied: true, Output: trimmed, Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.netbird_up":
		if key, ok := req.Args["setup_key"].(string); ok && key != "" {
			if !validSetupKeyRegex.MatchString(key) {
				return Response{Ok: false, Error: "invalid setup_key: must contain only alphanumeric characters, dashes, and underscores"}
			}
		}
		if mgmt, ok := req.Args["management_url"].(string); ok && mgmt != "" {
			if !isValidManagementURL(mgmt) {
				return Response{Ok: false, Error: "invalid management_url: must be a valid http or https URL without newlines or spaces"}
			}
		}

		baseDir := "/mnt/allod-storage"
		if envBase := os.Getenv("ALLOD_STORAGE_DIR"); envBase != "" {
			baseDir = envBase
		}
		dataDir := filepath.Join(baseDir, "network", "netbird")
		secDir := filepath.Join(baseDir, "network", "secrets")
		envFile := filepath.Join(secDir, "netbird.env")

		if !req.Plan {
			// Ensure kernel tun and wireguard drivers are loaded
			_ = exec.Command("modprobe", "tun").Run()
			_ = exec.Command("modprobe", "wireguard").Run()

			// Ensure host sysctls for WireGuard mesh forwarding
			_ = exec.Command("sysctl", "-w", "net.ipv4.conf.all.src_valid_mark=1").Run()
			_ = exec.Command("sysctl", "-w", "net.ipv4.ip_forward=1").Run()
			_ = exec.Command("sysctl", "-w", "net.ipv6.conf.all.forwarding=1").Run()

			_ = os.MkdirAll(dataDir, 0755)
			_ = os.MkdirAll(secDir, 0750)

			if key, ok := req.Args["setup_key"].(string); ok && key != "" {
				mgmt, _ := req.Args["management_url"].(string)
				if mgmt == "" {
					mgmt = "https://api.netbird.io:443"
				}
				envContent := fmt.Sprintf("# NetBird Sovereign Mesh Configuration\nNB_SETUP_KEY=%s\nNB_MANAGEMENT_URL=%s\nNB_DISABLE_DNS=true\n", key, mgmt)
				_ = os.WriteFile(envFile, []byte(envContent), 0600)
			} else if _, err := os.Stat(envFile); err != nil {
				defaultEnv := "# NetBird Sovereign Mesh Configuration\nNB_SETUP_KEY=\nNB_MANAGEMENT_URL=\nNB_DISABLE_DNS=true\n"
				_ = os.WriteFile(envFile, []byte(defaultEnv), 0600)
			}
		}

		if nbBin, err := exec.LookPath("netbird"); err == nil {
			var cmdArgs []string
			cmdArgs = append(cmdArgs, "up", "--disable-dns", "--wireguard-port", "51820")
			if key, ok := req.Args["setup_key"].(string); ok && key != "" {
				cmdArgs = append(cmdArgs, "--setup-key", key)
			}
			if mgmt, ok := req.Args["management_url"].(string); ok && mgmt != "" && mgmt != "https://api.netbird.io:443" {
				cmdArgs = append(cmdArgs, "--management-url", mgmt)
			}
			fullCmd := append([]string{nbBin}, cmdArgs...)
			plan := []string{strings.Join(fullCmd, " ")}
			if !req.Plan {
				// Ensure host firewall permits WireGuard UDP port
				_ = exec.Command("ufw", "allow", "51820/udp").Run()

				// Clean up any lingering container client now that host binary is active
				_ = exec.Command("podman", "stop", "allod-netbird").Run()
				_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()

				// Ensure netbird systemd service is enabled and running
				_ = exec.Command("systemctl", "enable", "--now", "netbird").Run()

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				out, err := exec.CommandContext(ctx, fullCmd[0], fullCmd[1:]...).CombinedOutput()
				if err != nil {
					return Response{Ok: false, Error: fmt.Sprintf("Errore netbird up nativo: %v (%s)", err, strings.TrimSpace(string(out)))}
				}
				return Response{Ok: true, Applied: true, Output: strings.TrimSpace(string(out)), Plan: plan}
			}
			return Response{Ok: true, Applied: false, Plan: plan}
		}

		fullCmd := []string{
			"podman", "run", "-d",
			"--name", "allod-netbird",
			"--replace",
			"--restart=always",
			"--privileged",
			"--network=host",
			"--device=/dev/net/tun",
			"-v", fmt.Sprintf("%s:/var/lib/netbird:Z", dataDir),
			"--env-file", envFile,
			"--env", "NB_DISABLE_DNS=true",
			"--env", "NB_WIREGUARD_PORT=51820",
			"docker.io/netbirdio/netbird:0.79.0",
		}
		plan := []string{strings.Join(fullCmd, " ")}
		if !req.Plan {
			// Clean up any legacy rootless user containers
			if userDirs, err := filepath.Glob("/run/user/[0-9]*"); err == nil {
				for _, dir := range userDirs {
					uid := filepath.Base(dir)
					_ = exec.Command("runuser", "-u", "#"+uid, "--", "podman", "rm", "-f", "network").Run()
					_ = exec.Command("runuser", "-u", "#"+uid, "--", "podman", "rm", "-f", "systemd-network").Run()
				}
			}

			// Clean up any lingering or orphan wt0 interface before creating container
			_ = exec.Command("ip", "link", "delete", "wt0").Run()

			// Stop and remove any prior root container to restart cleanly
			_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()

			// Clean up stale socket and lock files from prior runs in dataDir so new container doesn't fail on bind
			_ = os.Remove(filepath.Join(dataDir, "netbird.sock"))
			_ = os.Remove(filepath.Join(dataDir, "default.sock"))
			_ = os.Remove(filepath.Join(dataDir, "netbird.sock.lock"))

			// Ensure config.json explicitly sets WgPort to 51820 for deterministic IPv6 pinholes
			nbCfgPath := filepath.Join(dataDir, "config.json")
			if cfgBytes, err := os.ReadFile(nbCfgPath); err == nil {
				var rawCfg map[string]interface{}
				if err := json.Unmarshal(cfgBytes, &rawCfg); err == nil {
					if wp, ok := rawCfg["WgPort"].(float64); !ok || wp != 51820 {
						rawCfg["WgPort"] = 51820
						if updated, err := json.MarshalIndent(rawCfg, "", "  "); err == nil {
							_ = os.WriteFile(nbCfgPath, updated, 0600)
						}
					}
				}
			}

			// Enable podman-restart service so containers with --restart=always restart on boot
			_ = exec.Command("systemctl", "enable", "--now", "podman-restart.service").Run()

			_ = exec.Command("ufw", "allow", "51820/udp").Run()
			out, err := exec.Command(fullCmd[0], fullCmd[1:]...).CombinedOutput()
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore avvio container NetBird: %v (%s)", err, strings.TrimSpace(string(out)))}
			}
			return Response{Ok: true, Applied: true, Output: strings.TrimSpace(string(out)), Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.install_native":
		if key, ok := req.Args["setup_key"].(string); ok && key != "" {
			if !validSetupKeyRegex.MatchString(key) {
				return Response{Ok: false, Error: "invalid setup_key: must contain only alphanumeric characters, dashes, and underscores"}
			}
		}
		if mgmt, ok := req.Args["management_url"].(string); ok && mgmt != "" {
			if !isValidManagementURL(mgmt) {
				return Response{Ok: false, Error: "invalid management_url: must be a valid http or https URL without newlines or spaces"}
			}
		}
		plan := []string{
			"download https://pkgs.netbird.io/install.sh to verified temp script",
			"verify installer script headers and execute securely",
			"podman rm -f allod-netbird",
		}
		if !req.Plan {
			curlBin := resolveExecutable("curl", "/usr/bin/curl", "/bin/curl")
			if curlBin == "" {
				return Response{Ok: false, Error: "curl non trovato per l'installazione di NetBird"}
			}
			tmpScript := filepath.Join(os.TempDir(), fmt.Sprintf("netbird-install-%d.sh", time.Now().UnixNano()))
			defer os.Remove(tmpScript)

			downloadCmd := exec.Command(curlBin, "-fsSL", "https://pkgs.netbird.io/install.sh", "-o", tmpScript)
			if dOut, dErr := downloadCmd.CombinedOutput(); dErr != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore download installer NetBird: %v (%s)", dErr, strings.TrimSpace(string(dOut)))}
			}

			scriptBytes, readErr := os.ReadFile(tmpScript)
			if readErr != nil || len(scriptBytes) < 50 {
				return Response{Ok: false, Error: "Script di installazione NetBird non valido o vuoto"}
			}
			contentStr := string(scriptBytes)
			if !strings.HasPrefix(contentStr, "#!") || (!strings.Contains(contentStr, "netbird") && !strings.Contains(contentStr, "NETBIRD")) {
				return Response{Ok: false, Error: "Verifica integrità fallita: lo script scaricato non presenta gli header ufficiali NetBird"}
			}
			_ = os.Chmod(tmpScript, 0700)

			shBin := resolveExecutable("sh", "/bin/sh", "/usr/bin/sh")
			out, err := exec.Command(shBin, tmpScript).CombinedOutput()
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore installazione NetBird nativo: %v (%s)", err, strings.TrimSpace(string(out)))}
			}
			// Stop and remove any prior container client now that host binary is installed
			_ = exec.Command("podman", "stop", "allod-netbird").Run()
			_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()
			_ = exec.Command("ip", "link", "delete", "wt0").Run()

			// Auto-connect native NetBird if setup key is configured
			baseDir := "/mnt/allod-storage"
			if envBase := os.Getenv("ALLOD_STORAGE_DIR"); envBase != "" {
				baseDir = envBase
			}
			envFile := filepath.Join(baseDir, "network", "secrets", "netbird.env")
			setupKey := ""
			mgmtURL := "https://api.netbird.io:443"
			if envBytes, err := os.ReadFile(envFile); err == nil {
				for _, line := range strings.Split(string(envBytes), "\n") {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "NB_SETUP_KEY=") {
						setupKey = strings.Trim(strings.TrimPrefix(trimmed, "NB_SETUP_KEY="), `"'`)
					} else if strings.HasPrefix(trimmed, "NB_MANAGEMENT_URL=") {
						val := strings.Trim(strings.TrimPrefix(trimmed, "NB_MANAGEMENT_URL="), `"'`)
						if val != "" {
							mgmtURL = val
						}
					}
				}
			}
			if setupKey != "" {
				if nbBin, err := exec.LookPath("netbird"); err == nil {
					_ = exec.Command("ufw", "allow", "51820/udp").Run()
					_ = exec.Command("systemctl", "enable", "--now", "netbird").Run()
					cmdArgs := []string{"up", "--disable-dns", "--wireguard-port", "51820", "--setup-key", setupKey}
					if mgmtURL != "" && mgmtURL != "https://api.netbird.io:443" {
						cmdArgs = append(cmdArgs, "--management-url", mgmtURL)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					_ = exec.CommandContext(ctx, nbBin, cmdArgs...).Run()
					cancel()
				}
			}
			return Response{Ok: true, Applied: true, Output: string(out), Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.server_up":
		baseDir := "/mnt/allod-storage"
		if envBase := os.Getenv("ALLOD_STORAGE_DIR"); envBase != "" {
			baseDir = envBase
		}
		srvDir := filepath.Join(baseDir, "network", "server")
		dataDir := filepath.Join(srvDir, "data")
		cfgDir := filepath.Join(srvDir, "config")
		_ = os.MkdirAll(dataDir, 0755)
		_ = os.MkdirAll(cfgDir, 0755)

		domain := "127.0.0.1"
		if d, ok := req.Args["domain"].(string); ok && strings.TrimSpace(d) != "" {
			domain = strings.TrimSpace(d)
		}
		if !isValidDomainOrURL(domain) {
			return Response{Ok: false, Error: "invalid domain: must be a valid hostname, IP address, or http(s) URL without newlines or YAML control characters"}
		}
		port := 33073
		if p, ok := req.Args["port"].(float64); ok && p > 0 && p <= 65535 {
			port = int(p)
		} else if p, ok := req.Args["port"].(int); ok && p > 0 && p <= 65535 {
			port = p
		}
		dashPort := 8089
		if dp, ok := req.Args["dash_port"].(float64); ok && dp > 0 && dp <= 65535 {
			dashPort = int(dp)
		} else if dp, ok := req.Args["dash_port"].(int); ok && dp > 0 && dp <= 65535 {
			dashPort = dp
		}
		stunPort := 3478
		if sp, ok := req.Args["stun_port"].(float64); ok && sp > 0 && sp <= 65535 {
			stunPort = int(sp)
		} else if sp, ok := req.Args["stun_port"].(int); ok && sp > 0 && sp <= 65535 {
			stunPort = sp
		}

		exposedURL := fmt.Sprintf("http://%s:%d", domain, port)
		if strings.HasPrefix(domain, "http://") || strings.HasPrefix(domain, "https://") {
			exposedURL = domain
		} else if strings.Contains(domain, ".") && !strings.Contains(domain, "192.168.") && !strings.Contains(domain, "10.") && !strings.Contains(domain, "127.0.") {
			exposedURL = fmt.Sprintf("https://%s:%d", domain, port)
		}

		cfgFile := filepath.Join(cfgDir, "config.yaml")
		if _, err := os.Stat(cfgFile); os.IsNotExist(err) {
			authSecret := generateRandomKeyString(32)
			sessionKey := generateRandomKeyString(32)
			dataKey := generateRandomKeyString(32)

			cfgContent := fmt.Sprintf(`# NetBird Managed Server Configuration (Allod)
server:
  listenAddress: ":80"
  exposedAddress: "%s"
  stunPorts:
    - %d
  metricsPort: 9090
  healthcheckAddress: ":9000"
  logLevel: "info"
  logFile: "console"
  authSecret: "%s"
  dataDir: "/var/lib/netbird"
  auth:
    issuer: "%s/oauth2"
    signKeyRefreshEnabled: true
    sessionCookieEncryptionKey: "%s"
    dashboardRedirectURIs:
      - "http://%s:%d/nb-auth"
      - "http://%s:%d/nb-silent-auth"
    cliRedirectURIs:
      - "http://localhost:53000/"
  store:
    engine: "sqlite"
    encryptionKey: "%s"
`, exposedURL, stunPort, authSecret, exposedURL, sessionKey, domain, dashPort, domain, dashPort, dataKey)
			_ = os.WriteFile(cfgFile, []byte(cfgContent), 0600)
		}

		serverCmd := []string{
			"podman", "run", "-d",
			"--name", "allod-netbird-server",
			"--replace",
			"--restart=always",
			"-v", fmt.Sprintf("%s:/var/lib/netbird:Z", dataDir),
			"-v", fmt.Sprintf("%s:/etc/netbird/config.yaml:Z", cfgFile),
			"-p", fmt.Sprintf("%d:80", port),
			"-p", fmt.Sprintf("%d:%d/udp", stunPort, stunPort),
			"docker.io/netbirdio/netbird-server:0.79.0",
			"--config", "/etc/netbird/config.yaml",
		}

		dashCmd := []string{
			"podman", "run", "-d",
			"--name", "allod-netbird-dashboard",
			"--replace",
			"--restart=always",
			"-p", fmt.Sprintf("%d:80", dashPort),
			"--env", fmt.Sprintf("NETBIRD_MGMT_API_ENDPOINT=%s", exposedURL),
			"--env", fmt.Sprintf("NETBIRD_MGMT_GRPC_API_ENDPOINT=%s", exposedURL),
			"--env", "AUTH_AUDIENCE=netbird-dashboard",
			"--env", "AUTH_CLIENT_ID=netbird-dashboard",
			"--env", fmt.Sprintf("AUTH_AUTHORITY=%s/oauth2", exposedURL),
			"--env", "USE_AUTH0=false",
			"--env", "AUTH_SUPPORTED_SCOPES=openid profile email groups",
			"--env", "AUTH_REDIRECT_URI=/nb-auth",
			"--env", "AUTH_SILENT_REDIRECT_URI=/nb-silent-auth",
			"docker.io/netbirdio/dashboard:v2.94.0",
		}

		plan := []string{
			strings.Join(serverCmd, " "),
			strings.Join(dashCmd, " "),
		}

		if !req.Plan {
			_ = exec.Command("podman", "rm", "-f", "allod-netbird-server").Run()
			_ = exec.Command("podman", "rm", "-f", "allod-netbird-dashboard").Run()

			outSrv, errSrv := exec.Command(serverCmd[0], serverCmd[1:]...).CombinedOutput()
			if errSrv != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore avvio allod-netbird-server: %v (%s)", errSrv, strings.TrimSpace(string(outSrv)))}
			}
			outDash, errDash := exec.Command(dashCmd[0], dashCmd[1:]...).CombinedOutput()
			if errDash != nil {
				return Response{Ok: false, Error: fmt.Sprintf("Errore avvio allod-netbird-dashboard: %v (%s)", errDash, strings.TrimSpace(string(outDash)))}
			}
			return Response{
				Ok:      true,
				Applied: true,
				Output:  fmt.Sprintf("Server NetBird gestito avviato con successo!\nManagement URL: %s\nDashboard: http://%s:%d", exposedURL, domain, dashPort),
				Plan:    plan,
			}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.server_down":
		plan := []string{
			"podman rm -f allod-netbird-server",
			"podman rm -f allod-netbird-dashboard",
		}
		if !req.Plan {
			_ = exec.Command("podman", "stop", "allod-netbird-server").Run()
			_ = exec.Command("podman", "rm", "-f", "allod-netbird-server").Run()
			_ = exec.Command("podman", "stop", "allod-netbird-dashboard").Run()
			_ = exec.Command("podman", "rm", "-f", "allod-netbird-dashboard").Run()
			return Response{Ok: true, Applied: true, Output: "Server NetBird gestito e Dashboard rimossi con successo", Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.server_status":
		plan := []string{
			"podman ps --filter name=allod-netbird-server --format {{.Names}}",
			"podman ps --filter name=allod-netbird-dashboard --format {{.Names}}",
		}
		if !req.Plan {
			srvRunning := false
			dashRunning := false
			if out, err := exec.Command("podman", "ps", "--filter", "name=allod-netbird-server", "--format", "{{.Names}}").Output(); err == nil {
				if strings.Contains(string(out), "allod-netbird-server") {
					srvRunning = true
				}
			}
			if out, err := exec.Command("podman", "ps", "--filter", "name=allod-netbird-dashboard", "--format", "{{.Names}}").Output(); err == nil {
				if strings.Contains(string(out), "allod-netbird-dashboard") {
					dashRunning = true
				}
			}
			statusPayload, _ := json.Marshal(map[string]interface{}{
				"server_running":    srvRunning,
				"dashboard_running": dashRunning,
				"running":           srvRunning && dashRunning,
			})
			return Response{Ok: true, Applied: true, Output: string(statusPayload), Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.netbird_down":
		if nbBin, err := exec.LookPath("netbird"); err == nil {
			fullCmd := []string{nbBin, "down"}
			plan := []string{strings.Join(fullCmd, " "), "systemctl stop netbird", "ip link delete wt0"}
			if !req.Plan {
				out, _ := exec.Command(fullCmd[0], fullCmd[1:]...).CombinedOutput()
				_ = exec.Command("systemctl", "stop", "netbird").Run()
				_ = exec.Command("ip", "link", "delete", "wt0").Run()
				_ = exec.Command("podman", "stop", "allod-netbird").Run()
				_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()
				return Response{Ok: true, Applied: true, Output: strings.TrimSpace(string(out)), Plan: plan}
			}
			return Response{Ok: true, Applied: false, Plan: plan}
		}

		fullCmd := []string{"podman", "stop", "allod-netbird"}
		plan := []string{strings.Join(fullCmd, " "), "systemctl stop netbird", "ip link delete wt0"}
		if !req.Plan {
			_ = exec.Command("systemctl", "stop", "netbird").Run()
			_ = exec.Command("podman", "stop", "allod-netbird").Run()
			_ = exec.Command("podman", "rm", "-f", "allod-netbird").Run()
			_ = exec.Command("ip", "link", "delete", "wt0").Run()
			return Response{Ok: true, Applied: true, Output: "allod-netbird fermato", Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "network.zeroconfig_status":
		lanIP := getHostLANIP()
		netbirdIP := getHostNetBirdIP()

		avahiInstalled := false
		if _, err := exec.LookPath("avahi-daemon"); err == nil {
			avahiInstalled = true
		} else if _, err := os.Stat("/usr/sbin/avahi-daemon"); err == nil {
			avahiInstalled = true
		}

		avahiActive := false
		if out, err := exec.Command("systemctl", "is-active", "avahi-daemon").Output(); err == nil {
			if strings.TrimSpace(string(out)) == "active" {
				avahiActive = true
			}
		}

		wsddInstalled := false
		if _, err := exec.LookPath("wsdd"); err == nil {
			wsddInstalled = true
		} else if _, err := os.Stat("/usr/bin/wsdd"); err == nil {
			wsddInstalled = true
		} else if _, err := os.Stat("/usr/sbin/wsdd"); err == nil {
			wsddInstalled = true
		} else if _, err := os.Stat("/usr/local/bin/wsdd"); err == nil {
			wsddInstalled = true
		}

		wsddActive := false
		if out, err := exec.Command("systemctl", "is-active", "wsdd").Output(); err == nil {
			if strings.TrimSpace(string(out)) == "active" {
				wsddActive = true
			}
		}

		hostsConfigured := false
		if data, err := os.ReadFile("/etc/avahi/hosts"); err == nil {
			if strings.Contains(string(data), "allod.local") {
				hostsConfigured = true
			}
		}

		sambaServiceConfigured := false
		if _, err := os.Stat("/etc/avahi/services/samba.service"); err == nil {
			sambaServiceConfigured = true
		}

		status := "inactive"
		if avahiActive && wsddActive {
			status = "ready"
		} else if avahiActive || wsddActive {
			status = "degraded"
		}

		var wsddError string
		if !wsddActive && wsddInstalled {
			if jOut, err := exec.Command("journalctl", "-u", "wsdd", "-n", "8", "--no-pager").CombinedOutput(); err == nil && len(jOut) > 0 {
				wsddError = strings.TrimSpace(string(jOut))
			}
		}

		payload, _ := json.Marshal(map[string]interface{}{
			"avahi_installed":          avahiInstalled,
			"avahi_active":             avahiActive,
			"wsdd_installed":           wsddInstalled,
			"wsdd_active":              wsddActive,
			"wsdd_error":               wsddError,
			"hosts_configured":         hostsConfigured,
			"samba_service_configured": sambaServiceConfigured,
			"mdns_name":                "allod.local",
			"netbios_name":             "ALLOD",
			"lan_ip":                   lanIP,
			"netbird_ip":               netbirdIP,
			"netbird_active":           netbirdIP != "",
			"status":                   status,
		})
		return Response{Ok: true, Applied: true, Output: string(payload), Plan: []string{"check avahi-daemon and wsdd zero-config status"}}

	case "network.zeroconfig_setup":
		hostname, _ := req.Args["hostname"].(string)
		if hostname == "" {
			hostname = "allod"
		}
		cleanHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), ".local"))
		if !validHostnameRegex.MatchString(cleanHost) {
			return Response{Ok: false, Error: "invalid hostname: must be a valid DNS hostname (alphanumeric and hyphens, max 63 chars, no spaces or newlines)"}
		}
		lanIP := getHostLANIP()
		netbirdIP := getHostNetBirdIP()

		plan := []string{
			"apt-get install -y -q avahi-daemon wsdd avahi-utils samba restic",
			fmt.Sprintf("write /etc/avahi/hosts: %s %s.local", lanIP, cleanHost),
			"write /etc/avahi/services/samba.service for SMB & Bonjour Apple discovery",
			fmt.Sprintf("update /etc/hosts with: %s %s.local %s", lanIP, cleanHost, strings.ToUpper(cleanHost)),
			"write /etc/default/wsdd with WSDD_PARAMS=\"-n ALLOD -w WORKGROUP -4 -p\"",
			fmt.Sprintf("configure /etc/avahi/avahi-daemon.conf with host-name=%s and enable-reflector=yes", cleanHost),
			"configure /etc/samba/smb.conf with netbios name = ALLOD and workgroup = WORKGROUP",
			"systemctl unmask and restart avahi-daemon wsdd smbd nmbd systemd-resolved",
			"ufw allow 5353/udp 5355/udp 3702/udp 5357/tcp 137/udp 138/udp 139/tcp 445/tcp",
		}
		if netbirdIP != "" {
			plan = append(plan, fmt.Sprintf("netbird network route add --network %s/32 --name Allod-LAN", lanIP))
		}

		if !req.Plan {
			// 1. Ensure required zero-config packages are installed
			aptBin := resolveExecutable("apt-get", "/usr/bin/apt-get", "/bin/apt-get")
			cmdApt := exec.Command(aptBin, "install", "-y", "-q", "avahi-daemon", "wsdd", "avahi-utils", "samba", "restic")
			cmdApt.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			_ = cmdApt.Run()

			// 2. Configure /etc/avahi/hosts (FQDN ending in .local only)
			_ = os.MkdirAll("/etc/avahi", 0755)
			hostsContent := fmt.Sprintf("# Generated by Allod Zero-Config\n%s %s.local\n", lanIP, cleanHost)
			_ = os.WriteFile("/etc/avahi/hosts", []byte(hostsContent), 0644)

			// 3. Configure /etc/avahi/services/samba.service
			_ = os.MkdirAll("/etc/avahi/services", 0755)
			sambaSvc := fmt.Sprintf(`<?xml version="1.0" standalone='no'?>
<!DOCTYPE service-group SYSTEM "avahi-service.dtd">
<service-group>
  <name replace-wildcards="yes">Allod NAS</name>
  <service>
    <type>_smb._tcp</type>
    <port>445</port>
  </service>
  <service>
    <type>_device-info._tcp</type>
    <port>0</port>
    <txt-record>model=RackMac</txt-record>
  </service>
  <service>
    <type>_http._tcp</type>
    <port>8080</port>
    <txt-record>path=/</txt-record>
  </service>
</service-group>
`)
			_ = os.WriteFile("/etc/avahi/services/samba.service", []byte(sambaSvc), 0644)

			// 4. Configure Linux /etc/hosts for LLMNR & systemd-resolved
			if etcHostsData, err := os.ReadFile("/etc/hosts"); err == nil {
				etcHostsStr := string(etcHostsData)
				entry := fmt.Sprintf("%s %s.local %s", lanIP, cleanHost, strings.ToUpper(cleanHost))
				if strings.Contains(etcHostsStr, cleanHost+".local") {
					lines := strings.Split(etcHostsStr, "\n")
					for i, l := range lines {
						if strings.Contains(l, cleanHost+".local") {
							lines[i] = entry
						}
					}
					_ = os.WriteFile("/etc/hosts", []byte(strings.Join(lines, "\n")), 0644)
				} else {
					_ = os.WriteFile("/etc/hosts", []byte(strings.TrimRight(etcHostsStr, "\n")+"\n"+entry+"\n"), 0644)
				}
			}

			// 5. Configure /etc/default/wsdd
			_ = os.MkdirAll("/etc/default", 0755)
			wsddContent := "# /etc/default/wsdd - Allod WS-Discovery for Windows 10/11\nWSDD_PARAMS=\"-n ALLOD -w WORKGROUP -4 -p\"\n"
			_ = os.WriteFile("/etc/default/wsdd", []byte(wsddContent), 0644)

			// 6. Patch /etc/avahi/avahi-daemon.conf for host-name & reflector
			avahiConfPath := "/etc/avahi/avahi-daemon.conf"
			if confData, err := os.ReadFile(avahiConfPath); err == nil {
				patched := PatchAvahiDaemonConfig(string(confData), cleanHost)
				_ = os.WriteFile(avahiConfPath, []byte(patched), 0644)
			}

			// 7. Patch /etc/samba/smb.conf for NetBIOS and multi-user privacy
			_ = AutoHealSambaConfig()
			AutoBindPhotos()

			// 8. Ensure wsdd binary and systemd service unit exist
			_ = ensureWsddInstalledAndUnit()

			// 9. Enable, unmask, reset-failed and restart services
			systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
			_ = exec.Command(systemctlBin, "unmask", "avahi-daemon", "wsdd", "smbd", "nmbd").Run()
			_ = exec.Command(systemctlBin, "reset-failed", "avahi-daemon", "wsdd", "smbd", "nmbd").Run()
			_ = exec.Command(systemctlBin, "enable", "--now", "avahi-daemon", "wsdd", "smbd", "nmbd").Run()
			_ = exec.Command(systemctlBin, "restart", "avahi-daemon", "wsdd", "smbd", "nmbd", "systemd-resolved").Run()

			// 10. Firewall allow rules for mDNS, LLMNR, WSD, NetBIOS, SMB (scoped to LAN interface)
			if ufwBin, err := exec.LookPath("ufw"); err == nil {
				lanIface := getHostLANInterface(lanIP)
				if lanIface != "" {
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "5353", "proto", "udp").Run() // mDNS
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "5355", "proto", "udp").Run() // LLMNR
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "3702", "proto", "udp").Run() // WS-Discovery
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "5357", "proto", "tcp").Run() // WS-Discovery HTTP
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "137", "proto", "udp").Run()  // NetBIOS Name Service
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "138", "proto", "udp").Run()  // NetBIOS Datagram
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "139", "proto", "tcp").Run()  // NetBIOS Session
					_ = exec.Command(ufwBin, "allow", "in", "on", lanIface, "to", "any", "port", "445", "proto", "tcp").Run()  // SMB File Sharing
				} else {
					_ = exec.Command(ufwBin, "allow", "5353/udp").Run() // mDNS
					_ = exec.Command(ufwBin, "allow", "5355/udp").Run() // LLMNR
					_ = exec.Command(ufwBin, "allow", "3702/udp").Run() // WS-Discovery
					_ = exec.Command(ufwBin, "allow", "5357/tcp").Run() // WS-Discovery HTTP
					_ = exec.Command(ufwBin, "allow", "137/udp").Run()  // NetBIOS Name Service
					_ = exec.Command(ufwBin, "allow", "138/udp").Run()  // NetBIOS Datagram
					_ = exec.Command(ufwBin, "allow", "139/tcp").Run()  // NetBIOS Session
					_ = exec.Command(ufwBin, "allow", "445/tcp").Run()  // SMB File Sharing
				}
			}

			// 11. NetBird LAN route (if NetBird is installed and active)
			if nbBin, err := exec.LookPath("netbird"); err == nil && netbirdIP != "" {
				_ = exec.Command(nbBin, "network", "route", "add", "--network", lanIP+"/32", "--name", "Allod-LAN").Run()
			}

			outMsg := fmt.Sprintf("Zero-Config mDNS (%s.local), LLMNR e WS-Discovery (ALLOD) configurati e avviati per IP LAN %s", cleanHost, lanIP)
			return Response{Ok: true, Applied: true, Output: outMsg, Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "containers.prune":
		plan := []string{
			"podman container prune -f",
			"podman image prune -f",
			"systemctl reset-failed",
		}
		if !req.Plan {
			ctxC, cancelC := context.WithTimeout(context.Background(), 10*time.Second)
			cntOut, _ := exec.CommandContext(ctxC, "podman", "container", "prune", "-f").CombinedOutput()
			cancelC()

			ctxI, cancelI := context.WithTimeout(context.Background(), 15*time.Second)
			imgOut, _ := exec.CommandContext(ctxI, "podman", "image", "prune", "-f").CombinedOutput()
			cancelI()

			_ = exec.Command("systemctl", "reset-failed").Run()

			resPayload, _ := json.Marshal(map[string]string{
				"containers_pruned": strings.TrimSpace(string(cntOut)),
				"images_pruned":     strings.TrimSpace(string(imgOut)),
			})
			return Response{Ok: true, Applied: true, Output: string(resPayload), Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	case "backup.install_restic":
		plan := []string{"apt-get update", "apt-get install -y -q restic"}
		if !req.Plan {
			aptBin := resolveExecutable("apt-get", "/usr/bin/apt-get", "/bin/apt-get")
			if aptBin == "" {
				return Response{Ok: false, Error: "gestore pacchetti apt-get non trovato sul sistema"}
			}
			cmdUpdate := exec.Command(aptBin, "update")
			cmdUpdate.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			_ = cmdUpdate.Run()

			cmdApt := exec.Command(aptBin, "install", "-y", "-q", "restic")
			cmdApt.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			out, err := cmdApt.CombinedOutput()
			if err != nil {
				return Response{Ok: false, Error: fmt.Sprintf("installazione fallita: %v (%s)", err, strings.TrimSpace(string(out)))}
			}
			return Response{Ok: true, Applied: true, Output: "Client restic installato con successo sul sistema", Plan: plan}
		}
		return Response{Ok: true, Applied: false, Plan: plan}

	default:
		// Rifiuta tassativamente tutto ciò che non è nella lista chiusa
		return Response{Ok: false, Error: "Action not allowed: " + req.Action}
	}
}

// findNetBirdTarget looks for a NetBird container in root podman or in active user namespaces via runuser.
// Returns (containerName, runuserPrefix, isRunning, exists).
func findNetBirdTarget() (string, []string, bool, bool) {
	isMatch := func(name string) bool {
		return name == "allod-netbird" || name == "network" || name == "systemd-network" ||
			name == "network-netbird" || name == "systemd-network-netbird" ||
			strings.HasPrefix(name, "network-") || strings.HasPrefix(name, "systemd-network-")
	}

	// 1. Try root podman ps (running)
	if out, err := exec.Command("podman", "ps", "--format", "{{.Names}}").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			name := strings.TrimSpace(line)
			if isMatch(name) {
				return name, nil, true, true
			}
		}
	}

	// 2. Try rootless users in /run/user/<uid> (running)
	if userDirs, err := filepath.Glob("/run/user/[0-9]*"); err == nil {
		for _, dir := range userDirs {
			uid := filepath.Base(dir)
			if !isAllodUser(uid) {
				continue
			}
			prefix := []string{"runuser", "-u", "#" + uid, "--"}
			args := append(prefix, "podman", "ps", "--format", "{{.Names}}")
			if out, err := exec.Command(args[0], args[1:]...).Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					name := strings.TrimSpace(line)
					if isMatch(name) {
						return name, prefix, true, true
					}
				}
			}
		}
	}

	// 3. Try root podman ps -a (exists but stopped)
	if out, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			name := strings.TrimSpace(line)
			if isMatch(name) {
				return name, nil, false, true
			}
		}
	}

	// 4. Try rootless users in /run/user/<uid> (exists but stopped)
	if userDirs, err := filepath.Glob("/run/user/[0-9]*"); err == nil {
		for _, dir := range userDirs {
			uid := filepath.Base(dir)
			if !isAllodUser(uid) {
				continue
			}
			prefix := []string{"runuser", "-u", "#" + uid, "--"}
			args := append(prefix, "podman", "ps", "-a", "--format", "{{.Names}}")
			if out, err := exec.Command(args[0], args[1:]...).Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					name := strings.TrimSpace(line)
					if isMatch(name) {
						return name, prefix, false, true
					}
				}
			}
		}
	}

	return "allod-netbird", nil, false, false
}

// PatchSambaConfig ensures that smb.conf has multi-user isolation enabled:
// 1. [global] has "access based share enum = yes" so users only see shares they have access to
// 2. Every share with "valid users" has "access based share enum = yes" and "hide unreadable = yes"
// 3. Shared directories like [shares] or [public] have "hide unreadable = yes"
func PatchSambaConfig(content string) string {
	lines := strings.Split(content, "\n")
	var sectionOrder []string
	sectionLines := make(map[string][]string)
	var preLines []string
	currentSection := ""

	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			currentSection = trimmed[1 : len(trimmed)-1]
			sectionOrder = append(sectionOrder, currentSection)
			sectionLines[currentSection] = []string{l}
		} else if currentSection == "" {
			preLines = append(preLines, l)
		} else {
			sectionLines[currentSection] = append(sectionLines[currentSection], l)
		}
	}

	if len(sectionOrder) == 0 {
		if strings.TrimSpace(content) == "" {
			return "[global]\n   netbios name = ALLOD\n   workgroup = WORKGROUP\n   server string = Allod NAS\n   access based share enum = yes\n"
		}
		return "[global]\n   netbios name = ALLOD\n   workgroup = WORKGROUP\n   server string = Allod NAS\n   access based share enum = yes\n\n" + content
	}

	hasGlobal := false
	for _, sec := range sectionOrder {
		if strings.EqualFold(sec, "global") {
			hasGlobal = true
			break
		}
	}

	var output []string
	if !hasGlobal {
		output = append(output, "[global]", "   netbios name = ALLOD", "   workgroup = WORKGROUP", "   server string = Allod NAS", "   access based share enum = yes", "")
	}
	output = append(output, preLines...)

	for _, sec := range sectionOrder {
		secLower := strings.ToLower(sec)
		sLines := sectionLines[sec]

		if secLower == "global" {
			hasAccessBased := false
			hasNetbiosName := false
			hasWorkgroup := false
			hasServerString := false

			for _, sl := range sLines {
				st := strings.TrimSpace(sl)
				if strings.HasPrefix(st, "access based share enum") {
					hasAccessBased = true
				}
				if strings.HasPrefix(st, "netbios name") {
					hasNetbiosName = true
				}
				if strings.HasPrefix(st, "workgroup") {
					hasWorkgroup = true
				}
				if strings.HasPrefix(st, "server string") {
					hasServerString = true
				}
			}

			var newSec []string
			newSec = append(newSec, sLines[0])

			if !hasAccessBased {
				newSec = append(newSec, "   # Allod Multi-User Privacy & ACL Isolation")
				newSec = append(newSec, "   access based share enum = yes")
			}
			if !hasNetbiosName {
				newSec = append(newSec, "   # Allod NetBIOS Windows Discovery")
				newSec = append(newSec, "   netbios name = ALLOD")
			}
			if !hasWorkgroup {
				newSec = append(newSec, "   workgroup = WORKGROUP")
			}
			if !hasServerString {
				newSec = append(newSec, "   server string = Allod NAS")
			}

			for _, sl := range sLines[1:] {
				st := strings.TrimSpace(sl)
				if strings.HasPrefix(st, "netbios name") && !strings.Contains(st, "ALLOD") {
					newSec = append(newSec, "   netbios name = ALLOD")
				} else {
					newSec = append(newSec, sl)
				}
			}
			sLines = newSec
		} else {
			hasValidUsers := false
			hasAccessBased := false
			hasHideUnreadable := false
			hasGuestOk := false

			for _, sl := range sLines {
				st := strings.TrimSpace(sl)
				if strings.HasPrefix(st, "valid users") {
					hasValidUsers = true
				}
				if strings.HasPrefix(st, "access based share enum") {
					hasAccessBased = true
				}
				if strings.HasPrefix(st, "hide unreadable") {
					hasHideUnreadable = true
				}
				if strings.HasPrefix(st, "guest ok") {
					hasGuestOk = true
				}
			}

			if secLower == "shares" {
				// Strip trailing blank lines temporarily so appended directives stay inside [shares]
				var trailing []string
				for len(sLines) > 1 && strings.TrimSpace(sLines[len(sLines)-1]) == "" {
					trailing = append(trailing, sLines[len(sLines)-1])
					sLines = sLines[:len(sLines)-1]
				}
				hasBrowseable := false
				replacedValidUsers := false
				for i, sl := range sLines {
					st := strings.TrimSpace(sl)
					if strings.HasPrefix(st, "valid users") {
						if !replacedValidUsers {
							sLines[i] = "   valid users = @allod"
							replacedValidUsers = true
						}
					}
					if strings.HasPrefix(st, "browseable") {
						sLines[i] = "   browseable = no"
						hasBrowseable = true
					}
					if strings.HasPrefix(st, "guest ok") {
						sLines[i] = "   guest ok = no"
						hasGuestOk = true
					}
				}
				if !replacedValidUsers {
					sLines = append(sLines, "   valid users = @allod")
				}
				if !hasBrowseable {
					sLines = append(sLines, "   browseable = no")
				}
				if !hasGuestOk {
					sLines = append(sLines, "   guest ok = no")
				}
				if !hasHideUnreadable {
					sLines = append(sLines, "   hide unreadable = yes")
				}
				for i := len(trailing) - 1; i >= 0; i-- {
					sLines = append(sLines, trailing[i])
				}
			} else if hasValidUsers {
				if !hasAccessBased {
					sLines = append(sLines, "   access based share enum = yes")
				}
				if !hasHideUnreadable {
					sLines = append(sLines, "   hide unreadable = yes")
				}
				if hasGuestOk {
					for i, sl := range sLines {
						st := strings.TrimSpace(sl)
						if strings.HasPrefix(st, "guest ok") {
							sLines[i] = "   guest ok = no"
						}
					}
				} else {
					sLines = append(sLines, "   guest ok = no")
				}
			} else if secLower == "public" {
				if !hasHideUnreadable {
					sLines = append(sLines, "   hide unreadable = yes")
				}
				hasBrowseable := false
				for i, sl := range sLines {
					st := strings.TrimSpace(sl)
					if strings.HasPrefix(st, "browseable") {
						sLines[i] = "   browseable = yes"
						hasBrowseable = true
					}
				}
				if !hasBrowseable {
					sLines = append(sLines, "   browseable = yes")
				}
			}
		}

		output = append(output, sLines...)
	}

	return strings.Join(output, "\n")
}

func defaultDataOwner() string {
	if envUser := strings.TrimSpace(os.Getenv("ALLOD_USER")); envUser != "" {
		if _, err := user.Lookup(envUser); err == nil {
			return envUser
		}
	}
	if entries, err := os.ReadDir("/home"); err == nil {
		var candidates []string
		for _, e := range entries {
			if e.IsDir() && validNameRegex.MatchString(e.Name()) && e.Name() != "lost+found" {
				candidates = append(candidates, e.Name())
			}
		}
		if len(candidates) == 1 {
			return candidates[0]
		}
	}
	return "root"
}

// hardenModuleSecretsInRoot locks <modID>/secrets and any files inside to 0750/0640 owned by
// ownerUID:allodGID without following symlinks, and enforces 0640 on search/config/settings.yml
// while keeping a userns-mapped GID (never unmapped 'allod') inside the :Z,U container mount.
func hardenModuleSecretsInRoot(root *os.Root, modID string, ownerUID, ownerPrimaryGID, allodGID int) {
	secRel := modID + "/secrets"
	if fi, err := root.Lstat(secRel); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = ensureDirInRoot(root, secRel, 0750|os.ModeSetgid, ownerUID, allodGID)
		_ = fs.WalkDir(root.FS(), secRel, func(p string, d fs.DirEntry, err error) error {
			if err != nil || p == secRel || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if ownerUID >= 0 || allodGID >= 0 {
				_ = root.Lchown(p, ownerUID, allodGID)
			}
			if d.IsDir() {
				logFsErr("chmod", p, root.Chmod(p, 0750|os.ModeSetgid))
			} else if d.Type().IsRegular() {
				logFsErr("chmod", p, root.Chmod(p, 0640))
			}
			return nil
		})
	}
	if modID == "search" {
		settingsRel := "search/config/settings.yml"
		if fi, err := root.Lstat(settingsRel); err == nil && fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
			logFsErr("chmod", settingsRel, root.Chmod(settingsRel, 0640))
			if curUID, curGID, ok := fileOwnerIDs(fi); ok {
				if curUID == 0 && ownerUID > 0 {
					logFsErr("chown", settingsRel, root.Chown(settingsRel, ownerUID, ownerPrimaryGID))
				} else if curGID == allodGID {
					// Heal files set to unmapped host group 'allod' inside :Z,U mount,
					// which causes Podman rootless lchown EPERM on container start.
					targetGID := ownerPrimaryGID
					if curUID != 0 && curUID != ownerUID {
						targetGID = curUID
					}
					logFsErr("chown", settingsRel, root.Chown(settingsRel, -1, targetGID))
				}
			}
		}
	}
}

// PrepareModuleStorage initializes all required storage directories and config templates
// for a module under the storage root with group permissions (2775 root:allod-data).
func PrepareModuleStorage(storageRoot, modID string, clean bool) error {
	return PrepareModuleStorageAs(storageRoot, modID, clean, defaultDataOwner())
}

// PrepareModuleStorageAs initializes storage directories and config templates for modID,
// assigning data ownership to ownerUser:allod-data.
func PrepareModuleStorageAs(storageRoot, modID string, clean bool, ownerUser string) error {
	if !validNameRegex.MatchString(modID) {
		return fmt.Errorf("invalid module id: %s", modID)
	}

	if storageRoot == "" {
		storageRoot = getStorageBaseDir()
	}

	_ = exec.Command("groupadd", "-f", "allod").Run()
	_ = exec.Command("groupadd", "-f", "allod-data").Run()

	_ = os.MkdirAll(storageRoot, 0775)
	if fi, err := os.Stat(storageRoot); err == nil && fi.IsDir() {
		_ = exec.Command("chmod", "2775", storageRoot).Run()
		_ = exec.Command("chown", "root:allod-data", storageRoot).Run()
	}

	adminUser := strings.TrimSpace(ownerUser)
	if adminUser == "" {
		adminUser = "root"
	}
	if adminUser != "root" {
		addUserToAllodData(adminUser)
	}

	owner := "root:allod-data"
	if adminUser != "root" {
		owner = fmt.Sprintf("%s:allod-data", adminUser)
	}

	root, errRoot := os.OpenRoot(storageRoot)
	if errRoot != nil {
		return fmt.Errorf("open storage root: %w", errRoot)
	}
	defer root.Close()
	ownerUID, ownerGID := lookupOwnerIDs(owner)
	_, ownerPrimaryGID := lookupUserPrimaryIDs(adminUser)
	_, allodGID := lookupOwnerIDs(":allod")

	if clean {
		if fi, err := root.Lstat(modID); err == nil && fi.IsDir() {
			_ = root.RemoveAll(modID)
		}
	}

	var dirs []string
	switch modID {
	case "cloud":
		dirs = []string{
			filepath.Join(storageRoot, "cloud"),
			filepath.Join(storageRoot, "cloud", "html"),
			filepath.Join(storageRoot, "cloud", "data"),
			filepath.Join(storageRoot, "cloud", "postgres"),
			filepath.Join(storageRoot, "cloud", "secrets"),
		}
	case "photos":
		dirs = []string{
			filepath.Join(storageRoot, "photos"),
			filepath.Join(storageRoot, "photos", "upload"),
			filepath.Join(storageRoot, "photos", "postgres"),
			filepath.Join(storageRoot, "photos", "valkey"),
			filepath.Join(storageRoot, "photos", "secrets"),
		}
	case "backup":
		dirs = []string{
			filepath.Join(storageRoot, "backup"),
			filepath.Join(storageRoot, "backup", "vault"),
		}
	case "shares":
		dirs = []string{
			filepath.Join(storageRoot, "shares"),
			filepath.Join(storageRoot, "shares", "public"),
		}
	case "media":
		dirs = []string{
			filepath.Join(storageRoot, "media"),
			filepath.Join(storageRoot, "media", "config"),
			filepath.Join(storageRoot, "media", "cache"),
			filepath.Join(storageRoot, "media", "data"),
		}
	case "passwords":
		dirs = []string{
			filepath.Join(storageRoot, "passwords"),
			filepath.Join(storageRoot, "passwords", "data"),
			filepath.Join(storageRoot, "passwords", "secrets"),
		}
	case "search":
		dirs = []string{
			filepath.Join(storageRoot, "search"),
			filepath.Join(storageRoot, "search", "config"),
			filepath.Join(storageRoot, "search", "valkey"),
			filepath.Join(storageRoot, "search", "secrets"),
		}
	case "network":
		dirs = []string{
			filepath.Join(storageRoot, "network"),
			filepath.Join(storageRoot, "network", "netbird"),
			filepath.Join(storageRoot, "network", "secrets"),
		}
	case "odysseus":
		dirs = []string{
			filepath.Join(storageRoot, "odysseus"),
			filepath.Join(storageRoot, "odysseus", "data"),
			filepath.Join(storageRoot, "odysseus", "logs"),
			filepath.Join(storageRoot, "odysseus", "chroma"),
			filepath.Join(storageRoot, "odysseus", "secrets"),
			filepath.Join(storageRoot, "odysseus", "models"),
			filepath.Join(storageRoot, "odysseus", "local"),
		}
	case "ai-workspace":
		dirs = []string{
			filepath.Join(storageRoot, "ai-workspace"),
			filepath.Join(storageRoot, "ai-workspace", "data"),
			filepath.Join(storageRoot, "ai-workspace", "models"),
			filepath.Join(storageRoot, "ai-workspace", "config"),
			filepath.Join(storageRoot, "ai-workspace", "secrets"),
		}
	default:
		dirs = []string{
			filepath.Join(storageRoot, modID),
		}
	}

	for _, d := range dirs {
		rel, errRel := filepath.Rel(storageRoot, d)
		if errRel != nil {
			return errRel
		}
		slashRel := filepath.ToSlash(rel)
		switch {
		case slashRel == modID || slashRel == "shares/public":
			if err := ensureDirInRoot(root, rel, 0775|os.ModeSetgid, ownerUID, ownerGID); err != nil {
				return err
			}
		case slashRel == modID+"/secrets":
			if err := ensureDirInRoot(root, rel, 0750|os.ModeSetgid, ownerUID, allodGID); err != nil {
				return err
			}
		case modID == "odysseus":
			if fi, errStat := root.Lstat(slashRel); errStat == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return fmt.Errorf("refusing to operate on %s: not a real directory", slashRel)
				}
				if curUID, ok := fileOwnerUID(fi); ok && curUID == 0 && ownerUID > 0 {
					logFsErr("chown", slashRel, root.Chown(slashRel, ownerUID, ownerGID))
				}
			} else {
				if err := ensureDirInRoot(root, rel, 0777|os.ModeSetgid, ownerUID, ownerGID); err != nil {
					return err
				}
			}
			_ = chmodTreeWorldInRoot(root, slashRel)
		default:
			if err := ensureContainerVolumeDirInRoot(root, rel, ownerUID, ownerPrimaryGID); err != nil {
				return err
			}
		}
	}

	// Module specific file initializations
	if modID == "search" {
		secretKeyBytes := make([]byte, 32)
		_, _ = rand.Read(secretKeyBytes)
		if err := writeFileIfMissingInRoot(root, "search/secrets/searxng.env", []byte(fmt.Sprintf("SEARXNG_SECRET=%x\n", secretKeyBytes)), 0640, ownerUID, allodGID); err != nil {
			return err
		}
		settingsKey := make([]byte, 32)
		_, _ = rand.Read(settingsKey)
		defaultSettings := fmt.Sprintf("# SearXNG configuration for Allod\nuse_default_settings: true\ngeneral:\n  debug: false\n  instance_name: \"Allod Search\"\nserver:\n  secret_key: \"%x\"\n  limiter: false\n  bind_address: \"0.0.0.0\"\n  port: 8080\nredis:\n  url: \"redis://search-valkey:6379/0\"\nsearch:\n  safe_search: 0\n  autocomplete: \"google\"\nui:\n  infinite_scroll: true\n", settingsKey)
		if err := writeFileIfMissingInRoot(root, "search/config/settings.yml", []byte(defaultSettings), 0640, ownerUID, ownerPrimaryGID); err != nil {
			return err
		}
		vkUID, vkGID := ownerUID, ownerGID
		if fiVK, errVK := root.Lstat("search/valkey"); errVK == nil {
			if dirUID, dirGID, okVK := fileOwnerIDs(fiVK); okVK && dirUID > 0 {
				vkUID, vkGID = dirUID, dirGID
			}
		}
		valkeyConf := "# Allod Search: ephemeral in-memory Valkey cache (no RDB/AOF disk persistence)\nsave \"\"\nappendonly no\n"
		if err := writeFileIfMissingInRoot(root, "search/valkey/valkey.conf", []byte(valkeyConf), 0644, vkUID, vkGID); err != nil {
			return err
		}
	} else if modID == "passwords" {
		tokenBytes := make([]byte, 24)
		_, _ = rand.Read(tokenBytes)
		content := fmt.Sprintf("# Vaultwarden Password Manager Configuration for Allod\nSIGNUPS_ALLOWED=true\nINVITATIONS_ALLOWED=true\nWEBSOCKET_ENABLED=true\nROCKET_PORT=80\nADMIN_TOKEN=%x\n", tokenBytes)
		if err := writeFileIfMissingInRoot(root, "passwords/secrets/vaultwarden.env", []byte(content), 0640, ownerUID, allodGID); err != nil {
			return err
		}
	} else if modID == "ai-workspace" {
		secretBytes := make([]byte, 32)
		_, _ = rand.Read(secretBytes)
		envContent := BuildAIWorkspaceEnv(fmt.Sprintf("%x", secretBytes))
		if err := writeFileIfMissingInRoot(root, "ai-workspace/secrets/ai-workspace.env", []byte(envContent), 0640, ownerUID, allodGID); err != nil {
			return err
		}
		if err := writeFileIfMissingInRoot(root, "ai-workspace/config/config.yaml", []byte(DefaultAIWorkspaceConfigYAML()), 0644, ownerUID, ownerPrimaryGID); err != nil {
			return err
		}
	}

	hardenModuleSecretsInRoot(root, modID, ownerUID, ownerPrimaryGID, allodGID)

	return nil
}

// AutoHealStoragePermissions ensures that /mnt/allod-storage and module directories
// have traversable permissions (2775 root:allod-data), public shares are accessible to allod-data,
// and personal user shares in /mnt/allod-storage/shares/<user> have mode 2750 <user>:allod
// so that the unprivileged web panel and root services can compute sizes and backup without compromising privacy.
func AutoHealStoragePermissions() {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return
	}
	_ = exec.Command("groupadd", "-f", "allod").Run()
	_ = exec.Command("groupadd", "-f", "allod-data").Run()

	storageRoot := getStorageBaseDir()
	_, dataGID := lookupOwnerIDs(":allod-data")
	if fi, err := os.Lstat(storageRoot); err == nil && fi.IsDir() {
		if root, errRoot := os.OpenRoot(storageRoot); errRoot == nil {
			if err := ensureDirInRoot(root, ".", 0775|os.ModeSetgid, 0, dataGID); err != nil {
				log.Printf("[STORAGE] auto-heal root: %v", err)
			}
			_ = root.Close()
		} else {
			log.Printf("[STORAGE] open root %s: %v", storageRoot, errRoot)
		}

		for _, mod := range []string{"cloud", "photos", "backup", "media", "passwords", "search", "odysseus", "ai-workspace", "shares"} {
			if err := PrepareModuleStorage(storageRoot, mod, false); err != nil {
				log.Printf("[STORAGE] auto-heal module %s: %v", mod, err)
			}
		}
	}

	// Ensure all standard system users under /home are in allod-data
	if entries, err := os.ReadDir("/home"); err == nil {
		for _, e := range entries {
			if e.IsDir() && validNameRegex.MatchString(e.Name()) {
				addUserToAllodData(e.Name())
			}
		}
	}

	sharesDir := filepath.Join(storageRoot, "shares")
	if fi, err := os.Lstat(sharesDir); err == nil && fi.IsDir() {
		if root, errRoot := os.OpenRoot(storageRoot); errRoot == nil {
			if err := ensureDirInRoot(root, "shares", 0775|os.ModeSetgid, 0, dataGID); err != nil {
				log.Printf("[STORAGE] auto-heal shares: %v", err)
			}
			if fiPub, errP := root.Lstat("shares/public"); errP == nil && fiPub.IsDir() {
				if err := ensureDirInRoot(root, "shares/public", 0775|os.ModeSetgid, 0, dataGID); err != nil {
					log.Printf("[STORAGE] auto-heal shares/public: %v", err)
				}
			}
			_ = root.Close()
		} else {
			log.Printf("[STORAGE] open root %s: %v", storageRoot, errRoot)
		}

		if entries, errR := os.ReadDir(sharesDir); errR == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				uName := e.Name()
				if uName == "public" || uName == "photos" || uName == "media" || uName == "lost+found" || strings.HasPrefix(uName, ".") {
					continue
				}
				if validNameRegex.MatchString(uName) {
					addUserToAllodData(uName)
					if err := ensureUserShareDir(uName); err != nil {
						log.Printf("[STORAGE] auto-heal user share %s: %v", uName, err)
					}
				}
			}
		}
	}
}

// AutoHealSambaConfig checks /etc/samba/smb.conf and patches it if needed.
func AutoHealSambaConfig() error {
	AutoHealStoragePermissions()
	smbConf := "/etc/samba/smb.conf"
	data, err := os.ReadFile(smbConf)
	if err != nil {
		return nil // Samba not installed or file doesn't exist
	}
	original := string(data)
	patched := PatchSambaConfig(original)
	if patched != original {
		if err := writeFileAtomic(smbConf, []byte(patched), 0644); err != nil {
			return err
		}
		systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
		if systemctlBin != "" {
			_ = exec.Command(systemctlBin, "unmask", "smbd", "nmbd").Run()
			_ = exec.Command(systemctlBin, "restart", "smbd", "nmbd").Run()
		}
	}
	AutoBindPhotos()
	return nil
}

// generateRandomKeyString generates a cryptographically secure random base64 string.
func generateRandomKeyString(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// md4Hash computes the MD4 message digest according to RFC 1320.
func md4Hash(data []byte) [16]byte {
	var a, b, c, d uint32 = 0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476

	origLen := uint64(len(data))
	padLen := (56 - int((origLen+1)%64)) % 64
	if padLen < 0 {
		padLen += 64
	}
	padded := make([]byte, origLen+1+uint64(padLen)+8)
	copy(padded, data)
	padded[origLen] = 0x80
	binary.LittleEndian.PutUint64(padded[len(padded)-8:], origLen*8)

	for i := 0; i < len(padded); i += 64 {
		chunk := padded[i : i+64]
		var x [16]uint32
		for j := 0; j < 16; j++ {
			x[j] = binary.LittleEndian.Uint32(chunk[j*4 : (j+1)*4])
		}

		aa, bb, cc, dd := a, b, c, d

		// Round 1
		ff := func(a, b, c, d, k uint32, s uint) uint32 {
			t := a + ((b & c) | (^b & d)) + x[k]
			return (t << s) | (t >> (32 - s))
		}
		a = ff(a, b, c, d, 0, 3)
		d = ff(d, a, b, c, 1, 7)
		c = ff(c, d, a, b, 2, 11)
		b = ff(b, c, d, a, 3, 19)
		a = ff(a, b, c, d, 4, 3)
		d = ff(d, a, b, c, 5, 7)
		c = ff(c, d, a, b, 6, 11)
		b = ff(b, c, d, a, 7, 19)
		a = ff(a, b, c, d, 8, 3)
		d = ff(d, a, b, c, 9, 7)
		c = ff(c, d, a, b, 10, 11)
		b = ff(b, c, d, a, 11, 19)
		a = ff(a, b, c, d, 12, 3)
		d = ff(d, a, b, c, 13, 7)
		c = ff(c, d, a, b, 14, 11)
		b = ff(b, c, d, a, 15, 19)

		// Round 2
		gg := func(a, b, c, d, k uint32, s uint) uint32 {
			t := a + ((b & c) | (b & d) | (c & d)) + x[k] + 0x5a827999
			return (t << s) | (t >> (32 - s))
		}
		a = gg(a, b, c, d, 0, 3)
		d = gg(d, a, b, c, 4, 5)
		c = gg(c, d, a, b, 8, 9)
		b = gg(b, c, d, a, 12, 13)
		a = gg(a, b, c, d, 1, 3)
		d = gg(d, a, b, c, 5, 5)
		c = gg(c, d, a, b, 9, 9)
		b = gg(b, c, d, a, 13, 13)
		a = gg(a, b, c, d, 2, 3)
		d = gg(d, a, b, c, 6, 5)
		c = gg(c, d, a, b, 10, 9)
		b = gg(b, c, d, a, 14, 13)
		a = gg(a, b, c, d, 3, 3)
		d = gg(d, a, b, c, 7, 5)
		c = gg(c, d, a, b, 11, 9)
		b = gg(b, c, d, a, 15, 13)

		// Round 3
		hh := func(a, b, c, d, k uint32, s uint) uint32 {
			t := a + (b ^ c ^ d) + x[k] + 0x6ed9eba1
			return (t << s) | (t >> (32 - s))
		}
		a = hh(a, b, c, d, 0, 3)
		d = hh(d, a, b, c, 8, 9)
		c = hh(c, d, a, b, 4, 11)
		b = hh(b, c, d, a, 12, 15)
		a = hh(a, b, c, d, 2, 3)
		d = hh(d, a, b, c, 10, 9)
		c = hh(c, d, a, b, 6, 11)
		b = hh(b, c, d, a, 14, 15)
		a = hh(a, b, c, d, 1, 3)
		d = hh(d, a, b, c, 9, 9)
		c = hh(c, d, a, b, 5, 11)
		b = hh(b, c, d, a, 13, 15)
		a = hh(a, b, c, d, 3, 3)
		d = hh(d, a, b, c, 11, 9)
		c = hh(c, d, a, b, 7, 11)
		b = hh(b, c, d, a, 15, 15)

		a += aa
		b += bb
		c += cc
		d += dd
	}

	var res [16]byte
	binary.LittleEndian.PutUint32(res[0:4], a)
	binary.LittleEndian.PutUint32(res[4:8], b)
	binary.LittleEndian.PutUint32(res[8:12], c)
	binary.LittleEndian.PutUint32(res[12:16], d)
	return res
}

// toUTF16LE converts a string to little-endian UTF-16 bytes (standard Windows/NTLM format).
func toUTF16LE(s string) []byte {
	runes := utf16.Encode([]rune(s))
	b := make([]byte, len(runes)*2)
	for i, r := range runes {
		binary.LittleEndian.PutUint16(b[i*2:(i+1)*2], r)
	}
	return b
}

// ComputeNTLMHash computes the standard uppercase hexadecimal NTLM hash of a password string.
func ComputeNTLMHash(password string) string {
	h := md4Hash(toUTF16LE(password))
	return strings.ToUpper(hex.EncodeToString(h[:]))
}

func getHostLANIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		if localAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok && localAddr != nil {
			if ip := localAddr.IP.To4(); ip != nil && !ip.IsLoopback() {
				return ip.String()
			}
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			name := strings.ToLower(iface.Name)
			if strings.HasPrefix(name, "wt") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "podman") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
					if ipv4 := ipNet.IP.To4(); ipv4 != nil {
						return ipv4.String()
					}
				}
			}
		}
	}
	return "127.0.0.1"
}

func getHostLANInterface(lanIP string) string {
	if lanIP == "" || lanIP == "127.0.0.1" {
		return ""
	}
	target := net.ParseIP(lanIP)
	if target == nil {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := strings.ToLower(iface.Name)
		if strings.HasPrefix(name, "wt") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "podman") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok {
				if ipNet.IP.Equal(target) {
					return iface.Name
				}
			}
		}
	}
	return ""
}

func getHostNetBirdIP() string {
	if iface, err := net.InterfaceByName("wt0"); err == nil {
		if addrs, err := iface.Addrs(); err == nil {
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
					if ipv4 := ipNet.IP.To4(); ipv4 != nil {
						return ipv4.String()
					}
				}
			}
		}
	}
	return ""
}

// PatchAvahiDaemonConfig ensures [server] has host-name=<hostname> and [reflector] section has enable-reflector=yes.
func PatchAvahiDaemonConfig(content string, hostnames ...string) string {
	targetHost := "allod"
	if len(hostnames) > 0 && strings.TrimSpace(hostnames[0]) != "" {
		candidate := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostnames[0]), ".local"))
		if validHostnameRegex.MatchString(candidate) {
			targetHost = candidate
		}
	}

	lines := strings.Split(content, "\n")
	var result []string
	currentSection := ""
	serverSeen := false
	hostNameSet := false
	reflectorSeen := false
	reflectorEnabled := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if strings.EqualFold(currentSection, "server") && !hostNameSet {
				result = append(result, fmt.Sprintf("host-name=%s", targetHost))
				hostNameSet = true
			}
			if strings.EqualFold(currentSection, "reflector") && !reflectorEnabled {
				result = append(result, "enable-reflector=yes")
				reflectorEnabled = true
			}

			currentSection = strings.Trim(trimmed, "[]")
			if strings.EqualFold(currentSection, "server") {
				serverSeen = true
			}
			if strings.EqualFold(currentSection, "reflector") {
				reflectorSeen = true
			}
			result = append(result, line)
			continue
		}

		if strings.EqualFold(currentSection, "server") {
			lower := strings.ToLower(trimmed)
			if strings.HasPrefix(lower, "host-name=") || strings.HasPrefix(lower, "#host-name=") || strings.HasPrefix(lower, ";host-name=") {
				result = append(result, fmt.Sprintf("host-name=%s", targetHost))
				hostNameSet = true
				continue
			}
		}

		if strings.EqualFold(currentSection, "reflector") {
			lower := strings.ToLower(trimmed)
			if strings.HasPrefix(lower, "enable-reflector=") {
				result = append(result, "enable-reflector=yes")
				reflectorEnabled = true
				continue
			}
		}

		result = append(result, line)
	}

	if strings.EqualFold(currentSection, "server") && !hostNameSet {
		result = append(result, fmt.Sprintf("host-name=%s", targetHost))
		hostNameSet = true
	}
	if strings.EqualFold(currentSection, "reflector") && !reflectorEnabled {
		result = append(result, "enable-reflector=yes")
		reflectorEnabled = true
	}

	out := strings.Join(result, "\n")

	if !serverSeen {
		out = fmt.Sprintf("[server]\nhost-name=%s\n\n", targetHost) + out
	}
	if !reflectorSeen {
		out = strings.TrimRight(out, "\n") + "\n\n[reflector]\nenable-reflector=yes\n"
	}

	return out
}

const (
	wsddURL            = "https://raw.githubusercontent.com/christgau/wsdd/v0.8/src/wsdd.py"
	wsddExpectedSHA256 = "a25263168006443c80ce55783af3630c2d75bdb349542f50493cf77d0ed24de2"
)

func verifyWsddChecksum(data []byte) bool {
	sum := sha256.Sum256(data)
	return strings.EqualFold(hex.EncodeToString(sum[:]), wsddExpectedSHA256)
}

// ensureWsddInstalledAndUnit ensures wsdd executable exists, writes /etc/systemd/system/wsdd.service if missing, and reloads systemd.
func ensureWsddInstalledAndUnit() error {
	wsddBin := findExecutable("wsdd", "/usr/bin/wsdd", "/usr/sbin/wsdd", "/usr/local/bin/wsdd")
	if wsddBin == "" {
		// 1. Try apt-get install wsdd python3
		aptBin := findExecutable("apt-get", "/usr/bin/apt-get", "/bin/apt-get")
		if aptBin != "" {
			cmdApt := exec.Command(aptBin, "install", "-y", "-q", "wsdd", "python3")
			cmdApt.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			_ = cmdApt.Run()
		}
		wsddBin = findExecutable("wsdd", "/usr/bin/wsdd", "/usr/sbin/wsdd", "/usr/local/bin/wsdd")
	}

	// 2. Fallback: if apt package was not found, download official standalone wsdd.py pinned to release tag and verify SHA-256
	if wsddBin == "" {
		curlBin := findExecutable("curl", "/usr/bin/curl", "/bin/curl")
		if curlBin != "" {
			tmpPath := "/usr/local/bin/wsdd.tmp"
			if err := exec.Command(curlBin, "-fsSL", wsddURL, "-o", tmpPath).Run(); err == nil {
				if data, readErr := os.ReadFile(tmpPath); readErr == nil && verifyWsddChecksum(data) {
					if err := os.Rename(tmpPath, "/usr/local/bin/wsdd"); err == nil {
						_ = os.Chmod("/usr/local/bin/wsdd", 0755)
						wsddBin = findExecutable("wsdd", "/usr/local/bin/wsdd")
					}
				} else {
					log.Printf("[SECURITY] wsdd.py checksum verification failed; discarding downloaded binary")
					_ = os.Remove(tmpPath)
				}
			}
		}
	}

	if wsddBin == "" {
		return fmt.Errorf("wsdd executable not found and installation fallback failed")
	}

	// 3. Ensure /etc/default/wsdd exists with Allod NetBIOS configuration
	_ = os.MkdirAll("/etc/default", 0755)
	_ = os.WriteFile("/etc/default/wsdd", []byte("WSDD_PARAMS=\"-n ALLOD -w WORKGROUP -4 -p\"\n"), 0644)

	// 4. Ensure /etc/systemd/system/wsdd.service exists
	serviceFile := "/etc/systemd/system/wsdd.service"
	libService := "/lib/systemd/system/wsdd.service"
	_, errEtc := os.Stat(serviceFile)
	_, errLib := os.Stat(libService)

	if errEtc != nil && errLib != nil {
		unitContent := fmt.Sprintf(`[Unit]
Description=Allod Web Services Dynamic Discovery (WSDD) for Windows
Documentation=man:wsdd(8)
After=network.target network-online.target smbd.service
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=-/etc/default/wsdd
ExecStart=%s -n ALLOD -w WORKGROUP -4 -p
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`, wsddBin)
		_ = os.WriteFile(serviceFile, []byte(unitContent), 0644)
	}

	systemctlBin := resolveExecutable("systemctl", "/bin/systemctl", "/usr/bin/systemctl")
	if systemctlBin != "" {
		_ = exec.Command(systemctlBin, "daemon-reload").Run()
		_ = exec.Command(systemctlBin, "enable", "wsdd").Run()
	}

	return nil
}

func getStorageBaseDir() string {
	if env := os.Getenv("ALLOD_STORAGE_DIR"); env != "" {
		return filepath.Clean(env)
	}
	if fi, err := os.Stat("/mnt/allod-storage"); err == nil && fi.IsDir() {
		return "/mnt/allod-storage"
	}
	if fi, err := os.Stat("/data"); err == nil && fi.IsDir() {
		return "/data"
	}
	return "/mnt/allod-storage"
}

// runPodmanCmd executes a podman command in root or rootless namespace (via runuser).
func runPodmanCmd(args ...string) ([]byte, error) {
	// 1. Try root podman
	cmd := exec.Command("podman", args...)
	if out, err := cmd.CombinedOutput(); err == nil && len(out) > 0 {
		return out, nil
	}

	// 2. Try rootless users in /run/user/<uid> (only allod user or members of allod group)
	if userDirs, err := filepath.Glob("/run/user/[0-9]*"); err == nil {
		for _, dir := range userDirs {
			uid := filepath.Base(dir)
			if !isAllodUser(uid) {
				continue
			}
			prefix := []string{"runuser", "-u", "#" + uid, "--", "podman"}
			fullArgs := append(prefix, args...)
			c := exec.Command(fullArgs[0], fullArgs[1:]...)
			c.Env = append(os.Environ(), fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%s", uid))
			if out, err := c.CombinedOutput(); err == nil && len(out) > 0 {
				return out, nil
			}
		}
	}
	return nil, fmt.Errorf("podman command failed across root and rootless sessions")
}

// getImmichUploadMountSource inspects running or stopped Immich containers across root and rootless Podman
// to find the exact host path mounted to /usr/src/app/upload or /data.
func getImmichUploadMountSource() string {
	containers := []string{"photos", "systemd-photos", "immich-server", "systemd-immich-server"}
	formatArg := "--format={{range .Mounts}}{{if or (eq .Destination \"/usr/src/app/upload\") (eq .Destination \"/data\")}}{{.Source}} {{end}}{{end}}"
	for _, c := range containers {
		if out, err := runPodmanCmd("inspect", c, formatArg); err == nil {
			mounts := strings.Fields(string(out))
			for _, m := range mounts {
				cleanM := strings.TrimSpace(m)
				if fi, err := os.Stat(cleanM); err == nil && fi.IsDir() {
					return cleanM
				}
			}
		}
	}
	return ""
}

// countMediaFiles counts actual media files (photos, videos) in a directory recursively.
func countMediaFiles(dir string) int {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return 0
	}
	mediaExts := map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".heic": true, ".heif": true,
		".webp": true, ".gif": true, ".tiff": true, ".tif": true, ".mp4": true,
		".mov": true, ".mkv": true, ".avi": true, ".webm": true, ".dng": true,
		".raw": true, ".cr2": true, ".nef": true, ".arw": true,
	}
	count := 0
	maxScan := 500
	scanned := 0
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			n := strings.ToLower(d.Name())
			if n == "thumbs" || n == "profile" || n == "encoded-video" || n == "temp" || strings.HasPrefix(n, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		scanned++
		if scanned > maxScan {
			return filepath.SkipAll
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if mediaExts[ext] {
			count++
		}
		return nil
	})
	return count
}

type immichDbUser struct {
	id    string
	email string
	name  string
}

// parseImmichUserUUID matches an Allod username against Immich DB users using exact match.
// Returns the UUID if exactly 1 match is found; returns empty string if 0 or >1 (ambiguous).
func parseImmichUserUUID(psqlOutput, username string) string {
	userLower := strings.ToLower(strings.TrimSpace(username))
	if userLower == "" {
		return ""
	}

	lines := strings.Split(psqlOutput, "\n")
	var candidates []immichDbUser
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		parts := strings.Split(trimmed, "|")
		if len(parts) < 1 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		if !isValidUUID(id) {
			continue
		}
		email := ""
		if len(parts) >= 2 {
			email = strings.ToLower(strings.TrimSpace(parts[1]))
		}
		name := ""
		if len(parts) >= 3 {
			name = strings.ToLower(strings.TrimSpace(parts[2]))
		}
		candidates = append(candidates, immichDbUser{
			id:    id,
			email: email,
			name:  name,
		})
	}

	var matches []string
	for _, u := range candidates {
		// Exact match by UUID, email, or name
		if u.id == userLower || u.email == userLower || u.name == userLower {
			matches = append(matches, u.id)
			continue
		}
		// Exact match by email local-part (e.g. "mario" matches "mario@example.com")
		if emailParts := strings.Split(u.email, "@"); len(emailParts) > 0 && emailParts[0] == userLower {
			matches = append(matches, u.id)
			continue
		}
	}

	// Refuse ambiguous match (>1) or no match (0)
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

// queryImmichUserUUID queries Immich Postgres containers and returns the matched user UUID,
// and whether the database was successfully contacted.
func queryImmichUserUUID(username string) (uuid string, dbQueried bool) {
	if strings.TrimSpace(username) == "" {
		return "", false
	}
	pgContainers := []string{"photos-postgres", "systemd-photos-postgres", "immich-postgres", "immich_postgres"}
	for _, cName := range pgContainers {
		out, err := runPodmanCmd("exec", "-i", cName, "psql", "-U", "postgres", "-d", "immich", "-t", "-A", "-c", "SELECT id, email, name FROM users;")
		if err != nil || len(out) == 0 {
			continue
		}
		return parseImmichUserUUID(string(out), username), true
	}
	return "", false
}

func countShareUserDirs(baseShares string) int {
	entries, err := os.ReadDir(baseShares)
	if err != nil {
		return 0
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "public" || name == "photos" || name == "media" || name == "lost+found" || strings.HasPrefix(name, ".") {
			continue
		}
		if validNameRegex.MatchString(name) {
			count++
		}
	}
	return count
}

// findImmichPhotosSource searches for the actual photos directory of a user in Immich storage.
func findImmichPhotosSource(basePhotosRoot, username string) string {
	storageRoot := getStorageBaseDir()
	var rawRoots []string
	if basePhotosRoot != "" {
		rawRoots = append(rawRoots, basePhotosRoot)
	}
	if inspected := getImmichUploadMountSource(); inspected != "" {
		rawRoots = append(rawRoots, inspected)
	}
	rawRoots = append(rawRoots,
		filepath.Join(storageRoot, "photos", "upload"),
		filepath.Join(storageRoot, "photos"),
		"/mnt/allod-storage/photos/upload",
		"/mnt/allod-storage/photos",
		"/data/photos/upload",
		"/data/photos",
	)

	// Deduplicate roots, prioritizing explicitly provided basePhotosRoot
	var roots []string
	seenRoots := make(map[string]bool)
	if basePhotosRoot != "" {
		cleanBase := filepath.Clean(basePhotosRoot)
		roots = append(roots, cleanBase)
		seenRoots[cleanBase] = true
	}
	for _, r := range rawRoots {
		clean := filepath.Clean(r)
		if !seenRoots[clean] {
			seenRoots[clean] = true
			if fi, err := os.Stat(clean); err == nil && fi.IsDir() {
				roots = append(roots, clean)
			}
		}
	}
	if len(roots) == 0 {
		roots = append(roots, filepath.Join(storageRoot, "photos", "upload"))
	}

	primaryRoot := roots[0]

	var userUUID string
	if username != "" {
		if isValidUUID(username) {
			userUUID = username
		} else {
			var dbQueried bool
			userUUID, dbQueried = queryImmichUserUUID(username)
			sharesBase := filepath.Join(storageRoot, "shares")
			if os.Getenv("ALLOD_STORAGE_DIR") == "" && basePhotosRoot != "" {
				cleanBase := filepath.Clean(basePhotosRoot)
				if strings.HasSuffix(filepath.ToSlash(cleanBase), "/photos/upload") {
					sharesBase = filepath.Join(filepath.Dir(filepath.Dir(cleanBase)), "shares")
				}
			}
			// Only check disk for a single-user UUID if DB was unreachable and at most 1 user share exists
			if userUUID == "" && !dbQueried && countShareUserDirs(sharesBase) <= 1 {
				var diskUUIDs []string
				seenDiskUUID := make(map[string]bool)
				for _, r := range roots {
					for _, sub := range []string{"library", "upload"} {
						subPath := filepath.Join(r, sub)
						if entries, err := os.ReadDir(subPath); err == nil {
							for _, e := range entries {
								if !e.IsDir() {
									continue
								}
								candUUID := e.Name()
								if isValidUUID(candUUID) && !seenDiskUUID[candUUID] {
									seenDiskUUID[candUUID] = true
									diskUUIDs = append(diskUUIDs, candUUID)
								}
							}
						}
					}
				}
				if len(diskUUIDs) == 1 {
					userUUID = diskUUIDs[0]
				}
			}
		}
	}

	// Candidates must be strictly tied to THIS user (never scan or include other users' directories)
	var candidates []string
	seenCand := make(map[string]bool)
	addCandidate := func(c string) {
		clean := filepath.Clean(c)
		if !seenCand[clean] {
			seenCand[clean] = true
			candidates = append(candidates, clean)
		}
	}

	for _, r := range roots {
		if userUUID != "" {
			addCandidate(filepath.Join(r, "library", userUUID))
			addCandidate(filepath.Join(r, "upload", userUUID))
		}
		if username != "" && !isValidUUID(username) {
			addCandidate(filepath.Join(r, "library", username))
			addCandidate(filepath.Join(r, "upload", username))
		}
		if username == "" {
			addCandidate(filepath.Join(r, "library"))
			addCandidate(filepath.Join(r, "upload"))
		}
	}

	bestCandidate := ""
	bestScore := -1

	for _, cand := range candidates {
		cnt := countMediaFiles(cand)
		if cnt == 0 {
			continue
		}
		score := cnt * 10
		candNorm := filepath.ToSlash(cand)
		if strings.Contains(candNorm, "/library/") {
			score += 50
		}
		if userUUID != "" && strings.Contains(candNorm, userUUID) {
			score += 100
		}
		if username != "" && strings.Contains(strings.ToLower(candNorm), strings.ToLower(username)) {
			score += 100
		}
		if score > bestScore {
			bestScore = score
			bestCandidate = cand
		}
	}

	if bestCandidate != "" {
		return bestCandidate
	}

	// Fallbacks if no media files exist yet (must only point to this user's directory)
	if userUUID != "" {
		libUUID := filepath.Join(primaryRoot, "library", userUUID)
		if fi, err := os.Stat(libUUID); err == nil && fi.IsDir() {
			return libUUID
		}
		uplUUID := filepath.Join(primaryRoot, "upload", userUUID)
		if fi, err := os.Stat(uplUUID); err == nil && fi.IsDir() {
			return uplUUID
		}
		return libUUID
	}

	if username != "" {
		libUser := filepath.Join(primaryRoot, "library", username)
		if fi, err := os.Stat(libUser); err == nil && fi.IsDir() {
			return libUser
		}
		uplUser := filepath.Join(primaryRoot, "upload", username)
		if fi, err := os.Stat(uplUser); err == nil && fi.IsDir() {
			return uplUser
		}
		return libUser
	}

	return filepath.Join(primaryRoot, "library")
}

func updateFstabBindMount(src, tgt string, enabled bool) {
	data, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return
	}
	lines := strings.Split(string(data), "\n")
	var newLines []string
	bindEntry := fmt.Sprintf("%s %s none bind,ro,nofail 0 0", src, tgt)
	exists := false

	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.Contains(trimmed, tgt) && strings.Contains(trimmed, "bind") {
			if enabled {
				newLines = append(newLines, bindEntry)
				exists = true
			}
			// if !enabled, omit
		} else {
			newLines = append(newLines, l)
		}
	}
	if enabled && !exists {
		newLines = append(newLines, bindEntry)
	}
	_ = os.WriteFile("/etc/fstab", []byte(strings.Join(newLines, "\n")), 0644)
}

// AutoBindPhotos scans user shares in /mnt/allod-storage/shares and ensures Immich photos are bind-mounted.
func AutoBindPhotos() {
	storageRoot := getStorageBaseDir()
	baseShares := filepath.Join(storageRoot, "shares")
	basePhotosRoot := filepath.Join(storageRoot, "photos", "upload")

	entries, err := os.ReadDir(baseShares)
	if err != nil {
		return
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		uName := e.Name()
		if uName == "public" || uName == "photos" || uName == "media" || uName == "lost+found" || strings.HasPrefix(uName, ".") {
			continue
		}
		if !validNameRegex.MatchString(uName) {
			continue
		}
		tgt := filepath.Join(baseShares, uName, "photos")
		if !isAllowedPath(tgt) || !strings.HasPrefix(filepath.ToSlash(filepath.Clean(tgt)), filepath.ToSlash(baseShares)+"/") {
			continue
		}

		src := findImmichPhotosSource(basePhotosRoot, uName)
		if src == "" || !isAllowedPath(src) || strings.Contains(src, "..") {
			log.Printf("[PHOTOS] Immich photo library not found or invalid for user %s, skipping bind-mount", uName)
			continue
		}

		if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
			log.Printf("[PHOTOS] Immich photo source directory does not exist for user %s: %s, skipping bind-mount", uName, src)
			continue
		}

		tgtMedia := countMediaFiles(tgt)
		srcMedia := countMediaFiles(src)

		// If tgt already has media files, and src does not have more, keep current mount
		if tgtMedia > 0 && tgtMedia >= srcMedia {
			continue
		}

		// Otherwise, tgt has 0 media files (stale empty mount or unmounted), or src has media files:
		// Lazy unmount any existing stale/empty mount
		_ = exec.Command("umount", "-l", tgt).Run()

		_ = os.MkdirAll(tgt, 0750)

		if out, err := exec.Command("mount", "--bind", src, tgt).CombinedOutput(); err == nil {
			_ = exec.Command("mount", "-o", "remount,ro,bind", tgt).Run()
			updateFstabBindMount(src, tgt, true)
		} else {
			_ = out
		}
	}
}
