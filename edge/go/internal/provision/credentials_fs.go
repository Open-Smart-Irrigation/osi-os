//go:build linux

package provision

import (
	"errors"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// fsPolicy says who must own what. Production demands root:root and an
// effective uid of 0; tests name the current user. AncestorUIDs lists extra
// owners accepted for directories above the target parent, for environments
// whose temp roots are not root-owned.
type fsPolicy struct {
	UID, GID     uint32
	RequireRoot  bool
	AncestorUIDs []uint32
}

func productionFSPolicy() fsPolicy { return fsPolicy{RequireRoot: true} }

func (p fsPolicy) ancestorOwner(uid uint32) bool {
	return uid == 0 || uid == p.UID || slices.Contains(p.AncestorUIDs, uid)
}

// fsOps is the one place the module reaches the kernel for operations that
// can fail halfway. Each field is the real unix call; a test replaces one
// field to make that single call fail. It is not a virtual filesystem.
type fsOps struct {
	Openat   func(dirfd int, path string, flags int, mode uint32) (int, error)
	Mkdirat  func(dirfd int, path string, mode uint32) error
	Read     func(fd int, p []byte) (int, error)
	Write    func(fd int, p []byte) (int, error)
	Fsync    func(fd int) error
	Fchmod   func(fd int, mode uint32) error
	Fchown   func(fd int, uid, gid int) error
	Linkat   func(olddirfd int, oldpath string, newdirfd int, newpath string, flags int) error
	Renameat func(olddirfd int, oldpath string, newdirfd int, newpath string) error
	Unlinkat func(dirfd int, path string, flags int) error
	Close    func(fd int) error
}

func newFSOps() *fsOps {
	return &fsOps{
		Openat:   unix.Openat,
		Mkdirat:  unix.Mkdirat,
		Read:     unix.Read,
		Write:    unix.Write,
		Fsync:    unix.Fsync,
		Fchmod:   unix.Fchmod,
		Fchown:   unix.Fchown,
		Linkat:   unix.Linkat,
		Renameat: unix.Renameat,
		Unlinkat: unix.Unlinkat,
		Close:    unix.Close,
	}
}

type fileID struct{ Dev, Ino uint64 }

// fileSnap is what a snapshot compares: identity, size, owner, mode, link
// count and both change times.
type fileSnap struct {
	ID               fileID
	Size             int64
	Mode             uint32
	UID, GID         uint32
	Nlink            uint64
	MtimeNs, CtimeNs int64
}

func snapOf(st *unix.Stat_t) fileSnap {
	return fileSnap{
		ID:      fileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)},
		Size:    int64(st.Size),
		Mode:    uint32(st.Mode),
		UID:     st.Uid,
		GID:     st.Gid,
		Nlink:   uint64(st.Nlink),
		MtimeNs: int64(st.Mtim.Sec)*1000000000 + int64(st.Mtim.Nsec),
		CtimeNs: int64(st.Ctim.Sec)*1000000000 + int64(st.Ctim.Nsec),
	}
}

const (
	dirTargetParent = iota
	dirWork
)

const (
	credentialMaxPrivate = 1 << 16
	credentialFileMode   = 0o600
	credentialDirMode    = 0o700
)

func ancestorOK(pol fsPolicy, st *unix.Stat_t) bool {
	return pol.ancestorOwner(st.Uid) && (st.Mode&0o022 == 0 || st.Mode&unix.S_ISVTX != 0)
}

func finalDirOK(pol fsPolicy, st *unix.Stat_t, kind int) bool {
	if st.Uid != pol.UID || st.Gid != pol.GID {
		return false
	}
	if kind == dirWork {
		return st.Mode&0o7777 == credentialDirMode
	}
	return st.Mode&0o022 == 0
}

// openPinnedDir walks an absolute, clean path one component at a time from
// "/", each step an openat on the previous directory descriptor with
// O_NOFOLLOW|O_DIRECTORY, and returns a descriptor for the last directory.
// A symlink anywhere in the walk fails. Every directory above the last must
// be owned by an accepted owner and not writable by group or other unless
// sticky; the last one must satisfy the rule for its kind.
func openPinnedDir(ops *fsOps, pol fsPolicy, p string, kind int) (int, fileSnap, error) {
	if !strings.HasPrefix(p, "/") || p == "/" || path.Clean(p) != p {
		return -1, fileSnap{}, newCredentialError(phaseValidate, reasonPathInvalid, nil)
	}
	cur, err := ops.Openat(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fileSnap{}, newCredentialError(phaseMetadata, reasonOSError, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(cur, &st); err != nil {
		_ = ops.Close(cur)
		return -1, fileSnap{}, newCredentialError(phaseMetadata, reasonOSError, err)
	}
	if !ancestorOK(pol, &st) {
		_ = ops.Close(cur)
		return -1, fileSnap{}, newCredentialError(phaseMetadata, reasonUnsafePath, nil)
	}
	parts := strings.Split(p[1:], "/")
	for i, part := range parts {
		next, err := ops.Openat(cur, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = ops.Close(cur)
		if err != nil {
			reason := reasonOSError
			switch {
			case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
				reason = reasonUnsafePath
			case errors.Is(err, unix.ENOENT):
				reason = reasonPathMissing
			}
			return -1, fileSnap{}, newCredentialError(phaseValidate, reason, err)
		}
		cur = next
		if err := unix.Fstat(cur, &st); err != nil {
			_ = ops.Close(cur)
			return -1, fileSnap{}, newCredentialError(phaseMetadata, reasonOSError, err)
		}
		ok := ancestorOK(pol, &st)
		if i == len(parts)-1 {
			ok = finalDirOK(pol, &st, kind)
		}
		if !ok {
			_ = ops.Close(cur)
			return -1, fileSnap{}, newCredentialError(phaseMetadata, reasonUnsafePath, nil)
		}
	}
	return cur, snapOf(&st), nil
}

// stagingLeftover reports whether a staging directory for name is present.
// Diagnostic only: any failure answers false.
func stagingLeftover(ops *fsOps, dirfd int, name string) bool {
	fd, err := ops.Openat(dirfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() { _ = ops.Close(fd) }()
	prefix := "." + name + ".tmp-"
	buf := make([]byte, 8192)
	for {
		n, err := unix.ReadDirent(fd, buf)
		if err != nil || n <= 0 {
			return false
		}
		var names []string
		_, _, names = unix.ParseDirent(buf[:n], -1, names)
		for _, entry := range names {
			if strings.HasPrefix(entry, prefix) {
				return true
			}
		}
	}
}

// checkRegularSingle refuses anything but a regular file with one link and
// attaches the link-count diagnostic the legacy writer gave an operator.
func checkRegularSingle(ops *fsOps, dirfd int, name string, st *unix.Stat_t) error {
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return newCredentialError(phaseValidate, reasonUnsafeEntry, nil)
	}
	if st.Nlink != 1 {
		ce := newCredentialError(phaseValidate, reasonUnsafeEntry, nil)
		ce.LinkCount = int(st.Nlink)
		ce.StagingLeftover = stagingLeftover(ops, dirfd, name)
		return ce
	}
	return nil
}

type secureRead struct {
	Data []byte
	Snap fileSnap
}

// readSecureFile reads one private regular file. It looks at the name with
// lstat first, opens with O_NOFOLLOW|O_NONBLOCK so a FIFO or device cannot
// block, requires the same inode, one link, the policy owner and mode 0600
// before reading any byte, and checks the file did not change while reading.
// It never changes ownership or mode.
func readSecureFile(ops *fsOps, pol fsPolicy, dirfd int, name string, max int64) (secureRead, error) {
	var named unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return secureRead{}, newCredentialError(phaseValidate, reasonRequiredFileMissing, err)
		}
		return secureRead{}, newCredentialError(phaseMetadata, reasonOSError, err)
	}
	if err := checkRegularSingle(ops, dirfd, name, &named); err != nil {
		return secureRead{}, err
	}
	fd, err := ops.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return secureRead{}, newCredentialError(phaseRead, reasonOSError, err)
	}
	res, rerr := readOpened(ops, pol, fd, &named, max)
	if cerr := ops.Close(fd); cerr != nil && rerr == nil {
		rerr = newCredentialError(phaseCleanup, reasonOSError, cerr)
	}
	if rerr != nil {
		return secureRead{}, rerr
	}
	return res, nil
}

func readOpened(ops *fsOps, pol fsPolicy, fd int, named *unix.Stat_t, max int64) (secureRead, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return secureRead{}, newCredentialError(phaseMetadata, reasonOSError, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Dev != named.Dev || st.Ino != named.Ino {
		return secureRead{}, newCredentialError(phaseMetadata, reasonUnsafeEntry, nil)
	}
	if st.Uid != pol.UID || st.Gid != pol.GID || st.Mode&0o7777 != credentialFileMode {
		return secureRead{}, newCredentialError(phaseMetadata, reasonUnsafeMetadata, nil)
	}
	if int64(st.Size) > max {
		return secureRead{}, newCredentialError(phaseRead, reasonTooLarge, nil)
	}
	data := make([]byte, 0, int(st.Size))
	chunk := make([]byte, 4096)
	for {
		n, err := ops.Read(fd, chunk)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return secureRead{}, newCredentialError(phaseRead, reasonOSError, err)
		}
		if n <= 0 {
			break
		}
		data = append(data, chunk[:n]...)
		if int64(len(data)) > max {
			return secureRead{}, newCredentialError(phaseRead, reasonTooLarge, nil)
		}
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return secureRead{}, newCredentialError(phaseMetadata, reasonOSError, err)
	}
	if snapOf(&after) != snapOf(&st) || int64(len(data)) != int64(st.Size) {
		return secureRead{}, newCredentialError(phaseRead, reasonSnapshotChanged, nil)
	}
	return secureRead{Data: data, Snap: snapOf(&after)}, nil
}

// unlinkOwned removes name from dirfd only if it is still the inode this
// invocation created, and records any failure as a cleanup diagnostic.
func unlinkOwned(ops *fsOps, dirfd int, name string, id fileID, cleanup *[]credentialCleanupError) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			*cleanup = append(*cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
		}
		return
	}
	if (fileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}) != id {
		*cleanup = append(*cleanup, cleanupRecord(phaseCleanup, reasonStageChanged, nil))
		return
	}
	if err := ops.Unlinkat(dirfd, name, 0); err != nil {
		*cleanup = append(*cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
	}
}

// writeNewPrivateFile creates name exclusively with mode 0600, sets the
// policy owner, writes every byte, checks the byte count, fsyncs, closes,
// then reads the file back and compares bytes and identity. On any failure
// after the create it removes the file it made. It does not fsync dirfd.
func writeNewPrivateFile(ops *fsOps, pol fsPolicy, dirfd int, name string, content []byte, phase string, cleanup *[]credentialCleanupError) (fileSnap, error) {
	fd, err := ops.Openat(dirfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, credentialFileMode)
	if err != nil {
		reason := reasonOSError
		if errors.Is(err, unix.EEXIST) {
			reason = reasonAlreadyExists
		}
		return fileSnap{}, newCredentialError(phase, reason, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = ops.Close(fd)
		return fileSnap{}, newCredentialError(phase, reasonOSError, err)
	}
	id := fileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
	snap, werr := fillPrivateFile(ops, pol, fd, content, phase)
	if cerr := ops.Close(fd); cerr != nil && werr == nil {
		werr = newCredentialError(phase, reasonOSError, cerr)
	}
	if werr == nil {
		var res secureRead
		if res, werr = readSecureFile(ops, pol, dirfd, name, int64(len(content))+1); werr == nil {
			if res.Snap.ID != id || !slices.Equal(res.Data, content) {
				werr = newCredentialError(phaseVerify, reasonByteContentMismatch, nil)
			} else {
				snap = res.Snap
			}
		}
	}
	if werr != nil {
		unlinkOwned(ops, dirfd, name, id, cleanup)
		return fileSnap{}, werr
	}
	return snap, nil
}

func fillPrivateFile(ops *fsOps, pol fsPolicy, fd int, content []byte, phase string) (fileSnap, error) {
	if err := ops.Fchmod(fd, credentialFileMode); err != nil {
		return fileSnap{}, newCredentialError(phase, reasonOSError, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fileSnap{}, newCredentialError(phase, reasonOSError, err)
	}
	if st.Uid != pol.UID || st.Gid != pol.GID {
		if err := ops.Fchown(fd, int(pol.UID), int(pol.GID)); err != nil {
			return fileSnap{}, newCredentialError(phase, reasonOSError, err)
		}
		if err := ops.Fchmod(fd, credentialFileMode); err != nil {
			return fileSnap{}, newCredentialError(phase, reasonOSError, err)
		}
		if err := unix.Fstat(fd, &st); err != nil {
			return fileSnap{}, newCredentialError(phase, reasonOSError, err)
		}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != pol.UID || st.Gid != pol.GID || st.Mode&0o7777 != credentialFileMode {
		return fileSnap{}, newCredentialError(phase, reasonStageChanged, nil)
	}
	rest := content
	for len(rest) > 0 {
		n, err := ops.Write(fd, rest)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return fileSnap{}, newCredentialError(phase, reasonOSError, err)
		}
		if n <= 0 || n > len(rest) {
			return fileSnap{}, newCredentialError(phase, reasonShortWrite, nil)
		}
		rest = rest[n:]
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return fileSnap{}, newCredentialError(phase, reasonOSError, err)
	}
	if int64(st.Size) != int64(len(content)) {
		return fileSnap{}, newCredentialError(phase, reasonByteCountMismatch, nil)
	}
	if err := ops.Fsync(fd); err != nil {
		return fileSnap{}, newCredentialError(phaseFlush, reasonOSError, err)
	}
	return snapOf(&st), nil
}
