//go:build linux

package farmboot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// CreateFresh writes data as a new database at dbPath on a fresh card, with
// the same directory walk, directory rules and boot lock as AcquireAndHandoff
// under policy. It refuses with a sanitized OwnershipError and returns
// created=false with a nil error when the database already exists (it is then
// left to the ownership check).
//
// Order: the lock directory and the database directory are walked before the
// lock is taken, so an unsafe or symlinked directory refuses with nothing
// created, the lock file included; only a missing database directory is let
// through. Then the lock is taken, fresh runs again under it (fresh=false
// with an empty reason means the database exists), and only then are the
// missing database directory components made, each through walkDir, so a busy
// lock makes nothing. The data goes to a new randomly named file opened with
// O_EXCL in the pinned database directory, is synced, and is renamed into place
// with RENAME_NOREPLACE, so nothing else is opened for writing, truncated or
// replaced. The temporary name is removed on every path but a successful
// rename. The lock is released on return; the ownership check takes it again.
func CreateFresh(dbPath, lockPath string, policy FSPolicy, data []byte, fresh func() (bool, string)) (created bool, err error) {
	for _, p := range []string{dbPath, lockPath} {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || path.Dir(p) == "/" {
			return false, ownRefuse("request", "path")
		}
	}
	o := &owner{req: OwnershipRequest{Policy: policy}, lockFD: -1, mainFD: -1, walFD: -1, lockBase: path.Base(lockPath)}
	defer func() {
		if o.closeAll() {
			err = &OwnershipError{Phase: "close", Detail: "descriptor", HoldKept: true, CleanupFailed: true}
		}
	}()
	if o.lockParent, err = o.walkDir(path.Dir(lockPath), false); err != nil {
		return false, err
	}
	dbDir := path.Dir(dbPath)
	o.dbParent, err = o.walkDir(dbDir, true)
	missing := pathMissing(err)
	if err != nil && !missing {
		return false, err
	}
	if err := o.acquireLock(); err != nil {
		return false, err
	}
	if ok, reason := fresh(); reason != "" {
		return false, ownRefuse("fresh", reason)
	} else if !ok {
		return false, nil
	}
	if missing {
		if o.dbParent, err = o.makeDir(dbDir, true); err != nil {
			return false, err
		}
	}
	dir, base := o.dbParent.fd, path.Base(dbPath)

	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return false, ownRefuse("create", "io")
	}
	tmp := base + ".osi-create-" + hex.EncodeToString(random)
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return false, ownRefuse("create", "io")
	}
	renamed := false
	defer func() {
		if !renamed && unix.Unlinkat(dir, tmp, 0) != nil {
			err = &OwnershipError{Phase: "create", Detail: "cleanup", HoldKept: true, CleanupFailed: true}
		}
	}()
	file := os.NewFile(uintptr(fd), tmp)
	_, werr := file.Write(data)
	serr := file.Sync()
	cerr := file.Close()
	if werr != nil || serr != nil || cerr != nil {
		return false, ownRefuse("create", "io")
	}
	if err := unix.Renameat2(dir, tmp, dir, base, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return false, nil
		}
		return false, ownRefuse("create", "io")
	}
	renamed = true
	return publishedFresh(unix.Fsync(dir))
}

// Rename committed the file. A failed directory sync leaves crash durability uncertain.
func publishedFresh(syncErr error) (bool, error) {
	if syncErr != nil {
		log.Print("farm boot: database published but directory sync failed")
	}
	return true, nil
}

func pathMissing(err error) bool {
	var oe *OwnershipError
	return errors.As(err, &oe) && oe.Phase == "path" && oe.Detail == "missing"
}

// makeDir makes the missing components of p (mode 0755, parent synced) from
// the deepest existing directory down. Every parent is opened through walkDir
// as a non-strict leaf, so a component is only made in a directory the policy
// owner owns, and nothing is resolved through a symlink; the result is walked
// again under the caller's strictness.
func (o *owner) makeDir(p string, strict bool) (dirPin, error) {
	pin, err := o.walkDir(p, strict)
	if !pathMissing(err) {
		return pin, err
	}
	var parent dirPin
	if up := path.Dir(p); up == "/" {
		fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return dirPin{}, ownRefuse("path", "io")
		}
		parent.fd = fd
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil || !o.ancestorOK(&st) {
			_ = closeDescriptor(fd)
			return dirPin{}, ownRefuse("path", "unsafe")
		}
	} else if parent, err = o.makeDir(up, false); err != nil {
		return dirPin{}, err
	}
	merr := unix.Mkdirat(parent.fd, path.Base(p), 0o755)
	if merr == nil {
		merr = unix.Fsync(parent.fd)
	} else if errors.Is(merr, unix.EEXIST) {
		merr = nil
	}
	_ = closeDescriptor(parent.fd)
	if merr != nil {
		return dirPin{}, ownRefuse("create", "directory")
	}
	return o.walkDir(p, strict)
}
