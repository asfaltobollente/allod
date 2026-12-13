package helper

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// lookupOwnerIDs resolves "user:group" into numeric ids (-1 = leave unchanged).
func lookupOwnerIDs(owner string) (uid, gid int) {
	uid, gid = -1, -1
	parts := strings.SplitN(owner, ":", 2)
	if len(parts) > 0 && parts[0] != "" {
		if u, err := user.Lookup(parts[0]); err == nil {
			if n, errN := strconv.Atoi(u.Uid); errN == nil {
				uid = n
			}
		}
	}
	if len(parts) == 2 && parts[1] != "" {
		if g, err := user.LookupGroup(parts[1]); err == nil {
			if n, errN := strconv.Atoi(g.Gid); errN == nil {
				gid = n
			}
		}
	}
	return uid, gid
}

// lookupUserPrimaryIDs resolves username into its numeric primary UID and GID (-1 if unknown).
func lookupUserPrimaryIDs(username string) (uid, gid int) {
	uid, gid = -1, -1
	if username == "" {
		return uid, gid
	}
	if u, err := user.Lookup(username); err == nil {
		if n, errN := strconv.Atoi(u.Uid); errN == nil {
			uid = n
		}
		if g, errG := strconv.Atoi(u.Gid); errG == nil {
			gid = g
		}
	}
	return uid, gid
}

// logFsErr reports a non-fatal chmod/chown failure (e.g. unprivileged dev run, exotic filesystem).
func logFsErr(op, rel string, err error) {
	if err == nil || errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		return
	}
	log.Printf("[STORAGE] %s %s: %v", op, rel, err)
}

// ensureDirInRoot creates rel inside root, refusing symlinks, then applies mode and owner.
func ensureDirInRoot(root *os.Root, rel string, mode os.FileMode, uid, gid int) error {
	slashRel := filepath.ToSlash(rel)
	if slashRel != "." {
		if err := root.MkdirAll(slashRel, 0775); err != nil {
			return fmt.Errorf("mkdir %s: %w", slashRel, err)
		}
	}
	fi, err := root.Lstat(slashRel)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("refusing to operate on %s: not a real directory", slashRel)
	}
	logFsErr("chmod", slashRel, root.Chmod(slashRel, mode))
	logFsErr("chown", slashRel, root.Chown(slashRel, uid, gid))
	return nil
}

// applyTreePermsInRoot applies owner (when uid >= 0 || gid >= 0) and permission bits
// recursively inside root without following symlinks.
func applyTreePermsInRoot(root *os.Root, rel string, uid, gid int, rwMask, execMask os.FileMode) error {
	return fs.WalkDir(root.FS(), filepath.ToSlash(rel), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if uid >= 0 || gid >= 0 {
			_ = root.Lchown(p, uid, gid)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, errI := d.Info()
		if errI != nil {
			return nil
		}
		mode := info.Mode()
		add := rwMask
		if mode.IsDir() || mode.Perm()&0111 != 0 {
			add |= execMask
		}
		if mode.IsDir() || mode.IsRegular() {
			_ = root.Chmod(p, mode.Perm()|add|(mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)))
		}
		return nil
	})
}

// chownTreeInRoot applies owner and g+rwX (or g+rX when groupWrite is false)
// recursively without following symlinks.
func chownTreeInRoot(root *os.Root, rel string, uid, gid int, groupWrite bool) error {
	var rwMask os.FileMode = 0040
	if groupWrite {
		rwMask = 0060
	}
	return applyTreePermsInRoot(root, rel, uid, gid, rwMask, 0010)
}

// ensureUserShareDir prepares /mnt/allod-storage/shares and shares/<username> safely via os.Root.
func ensureUserShareDir(username string) error {
	if !validNameRegex.MatchString(username) {
		return fmt.Errorf("invalid username %q", username)
	}
	root, err := os.OpenRoot(getStorageBaseDir())
	if err != nil {
		return fmt.Errorf("open storage root: %w", err)
	}
	defer root.Close()

	_, dataGID := lookupOwnerIDs(":allod-data")
	if err := ensureDirInRoot(root, "shares", 0775|os.ModeSetgid, 0, dataGID); err != nil {
		return err
	}

	userUID, allodGID := lookupOwnerIDs(username + ":allod")
	relUser := "shares/" + username
	if err := ensureDirInRoot(root, relUser, 0750|os.ModeSetgid, userUID, allodGID); err != nil {
		return err
	}
	return chownTreeInRoot(root, relUser, userUID, allodGID, false)
}

// ensureShareApplyDirs creates and sets permissions on share path, public folder,
// and media subfolders strictly inside getStorageBaseDir() via os.Root.
func ensureShareApplyDirs(path string) error {
	storageBase := getStorageBaseDir()
	rel, err := filepath.Rel(storageBase, path)
	if err != nil {
		return fmt.Errorf("share path must be inside storage base dir %s: %w", storageBase, err)
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == ".." || strings.HasPrefix(relSlash, "../") || filepath.IsAbs(rel) {
		return fmt.Errorf("share path %s is outside storage base dir %s", path, storageBase)
	}
	root, errRoot := os.OpenRoot(storageBase)
	if errRoot != nil {
		return fmt.Errorf("open storage root: %w", errRoot)
	}
	defer root.Close()

	_, dataGID := lookupOwnerIDs(":allod-data")
	if err := ensureDirInRoot(root, relSlash, 0775|os.ModeSetgid, 0, dataGID); err != nil {
		return err
	}
	pubRel := filepath.ToSlash(filepath.Join(relSlash, "public"))
	if strings.HasSuffix(filepath.ToSlash(path), "/public") {
		pubRel = relSlash
	}
	if err := ensureDirInRoot(root, pubRel, 0775|os.ModeSetgid, 0, dataGID); err != nil {
		return err
	}
	for _, sub := range []string{"film", "musica", "serie", "movies", "tv", "music"} {
		if err := ensureDirInRoot(root, filepath.ToSlash(filepath.Join(pubRel, sub)), 0775|os.ModeSetgid, 0, dataGID); err != nil {
			return err
		}
	}
	return nil
}

// chmodTreeWorldInRoot applies go+rwX recursively inside root without following symlinks
// (used for non-root containers such as Odysseus storage subdirs).
func chmodTreeWorldInRoot(root *os.Root, rel string) error {
	return applyTreePermsInRoot(root, rel, -1, -1, 0066, 0011)
}

// isContainerOwnedUID returns true when fi is owned by a non-root UID distinct from ownerUID
// (e.g. a rootless Podman subuid mapped for valkey, postgres, www-data, or searxng).
func isContainerOwnedUID(fi os.FileInfo, ownerUID int) bool {
	curUID, ok := fileOwnerUID(fi)
	return ok && ownerUID >= 0 && curUID != 0 && curUID != ownerUID
}

// ensureContainerVolumeDirInRoot creates a container-managed volume subdir with 0755 (no setgid)
// when missing. Once created, it never steals container subuid ownership or overwrites modes
// (such as Postgres 0700 or Valkey /data permissions); it only reassigns from host root (uid 0)
// to a non-root panel ownerUID so rootless Podman :Z,U can mount it.
func ensureContainerVolumeDirInRoot(root *os.Root, rel string, ownerUID, ownerGID int) error {
	slashRel := filepath.ToSlash(rel)
	fi, err := root.Lstat(slashRel)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("refusing to operate on %s: not a real directory", slashRel)
		}
		if curUID, ok := fileOwnerUID(fi); ok && curUID == 0 && ownerUID > 0 {
			logFsErr("chown", slashRel, root.Chown(slashRel, ownerUID, ownerGID))
			logFsErr("chmod", slashRel, root.Chmod(slashRel, 0755))
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := root.MkdirAll(slashRel, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", slashRel, err)
	}
	fi, err = root.Lstat(slashRel)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("refusing to operate on %s: not a real directory", slashRel)
	}
	logFsErr("chmod", slashRel, root.Chmod(slashRel, 0755))
	logFsErr("chown", slashRel, root.Chown(slashRel, ownerUID, ownerGID))
	return nil
}

// writeFileIfMissingInRoot creates rel with data when absent/empty, refusing symlinks.
// Existing files owned by a container subuid keep their UID so container processes keep access.
func writeFileIfMissingInRoot(root *os.Root, rel string, data []byte, mode os.FileMode, uid, gid int) error {
	slashRel := filepath.ToSlash(rel)
	fi, err := root.Lstat(slashRel)
	if err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to operate on %s: symlink", slashRel)
	}
	targetUID := uid
	if err != nil || fi.Size() == 0 {
		if errW := root.WriteFile(slashRel, data, mode); errW != nil {
			return errW
		}
	} else if isContainerOwnedUID(fi, uid) {
		targetUID = -1
	}
	logFsErr("chmod", slashRel, root.Chmod(slashRel, mode))
	logFsErr("chown", slashRel, root.Chown(slashRel, targetUID, gid))
	return nil
}
