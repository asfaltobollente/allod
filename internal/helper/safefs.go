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
	if err := root.MkdirAll(slashRel, 0775); err != nil {
		return fmt.Errorf("mkdir %s: %w", slashRel, err)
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

// chownTreeInRoot applies owner and g+rwX recursively without following symlinks.
func chownTreeInRoot(root *os.Root, rel string, uid, gid int) error {
	return applyTreePermsInRoot(root, rel, uid, gid, 0060, 0010)
}

// chmodTreeWorldInRoot applies go+rwX recursively inside root without following symlinks
// (used for non-root containers such as Odysseus storage subdirs).
func chmodTreeWorldInRoot(root *os.Root, rel string) error {
	return applyTreePermsInRoot(root, rel, -1, -1, 0066, 0011)
}

// writeFileIfMissingInRoot creates rel with data when absent/empty, refusing symlinks.
func writeFileIfMissingInRoot(root *os.Root, rel string, data []byte, mode os.FileMode, uid, gid int) error {
	slashRel := filepath.ToSlash(rel)
	fi, err := root.Lstat(slashRel)
	if err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to operate on %s: symlink", slashRel)
	}
	if err != nil || fi.Size() == 0 {
		if errW := root.WriteFile(slashRel, data, mode); errW != nil {
			return errW
		}
	}
	logFsErr("chmod", slashRel, root.Chmod(slashRel, mode))
	logFsErr("chown", slashRel, root.Chown(slashRel, uid, gid))
	return nil
}
