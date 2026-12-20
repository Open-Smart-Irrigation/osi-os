//go:build linux

package farmboot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"osi-edge/internal/store"
)

// Ownership of a staged farm database (slice 2): one process owns the
// destination generation, nothing else may open it, and the same path that was
// inspected is the one the runtime opens.
//
// Boundary. The caller supplies, in process, independent claims about the
// staged set: the selected and held generation, an active hold, the SHA-256 of
// the main file and of the -wal (if any), and whether the stage may have its
// derived -shm touched. This module streams those files through pinned
// descriptors and refuses when they disagree. SQLite finding a valid schema
// proves nothing about whether two independently copied files belong to one
// generation, so a valid set that does not match the claims refuses. A WAL-mode
// stage claimed to have no WAL is inspected with immutable=1 and must have no
// -wal, -shm or -journal until the writable guard has run; a claimed WAL is
// always read as a WAL. The claims are not evidence of where the stage came
// from. The production provider measures the local files on the new card.
//
// The flock on the lock file is cooperative serialisation between cooperating
// processes. Linux has no compare-and-swap for a path against a non-cooperating
// privileged writer; this narrows the window with pinned directories, identity
// rechecks around the handoff and the five exact holds, and no more. The
// retained source card is never opened.

// StageEvidence is the owner's claim about the staged set.
type StageEvidence struct {
	SelectedGeneration string
	HeldGeneration     string
	HoldActive         bool
	DisposableStage    bool // the stage may have its derived -shm created or modified
	WALPresent         bool
	MainSHA256         string
	WALSHA256          string
}

// FSPolicy says who may own the objects. The zero value is strict root:root.
// A non-root policy is explicit, trusted, in-process configuration and exists
// for tests; nothing reads it from the environment or the command line.
type FSPolicy struct {
	UID, GID     uint32
	AllowNonRoot bool
	AncestorUIDs []uint32
}

// OwnershipRequest names everything a handoff needs.
type OwnershipRequest struct {
	Reference              *Reference
	Stage                  StageEvidence
	DBPath                 string // the staged database and the runtime database
	LockPath               string
	AccountLinkJournalPath string
	IdentitySentinelPath   string
	Recheck                func(context.Context) error
	Policy                 FSPolicy
}

// OwnershipError names a phase and one fixed detail. It carries no path, SQL,
// callback text or cause, and a refusal always keeps the hold.
type OwnershipError struct {
	Phase         string
	Detail        string
	HoldKept      bool
	CleanupFailed bool
}

func (e *OwnershipError) Error() string {
	return "farm database ownership refused: " + e.Phase + "/" + e.Detail
}

func ownRefuse(phase, detail string) error {
	return &OwnershipError{Phase: phase, Detail: detail, HoldKept: true}
}

// closeDescriptor is the one place a descriptor is closed, so a test can make
// a close fail.
var closeDescriptor = unix.Close

type fileIdent struct{ Dev, Ino uint64 }

type memberSnap struct {
	id      fileIdent
	size    int64
	mtimeNs int64
	ctimeNs int64
	nlink   uint64
	uid     uint32
	gid     uint32
	mode    uint32
}

func snapOf(st *unix.Stat_t) memberSnap {
	return memberSnap{
		id:      fileIdent{Dev: uint64(st.Dev), Ino: uint64(st.Ino)},
		size:    int64(st.Size),
		mtimeNs: int64(st.Mtim.Sec)*1000000000 + int64(st.Mtim.Nsec),
		ctimeNs: int64(st.Ctim.Sec)*1000000000 + int64(st.Ctim.Nsec),
		nlink:   uint64(st.Nlink),
		uid:     st.Uid,
		gid:     st.Gid,
		mode:    uint32(st.Mode),
	}
}

type dirPin struct {
	fd     int
	path   string
	strict bool
	id     fileIdent
}

type owner struct {
	req                                       OwnershipRequest
	ref                                       *Reference
	lockParent, dbParent, journalPin, sentPin dirPin
	lockFD, mainFD, walFD                     int
	lockID                                    fileIdent
	mainSnap, walSnap                         memberSnap
	dbBase, lockBase, journalBase, sentBase   string
	walMode                                   bool
	report                                    store.SidecarReport
	closed                                    bool
	read                                      bool // the inspection read has started: SQLite has opened the stage
	confirmed                                 bool // confirmRefusal has re-digested the members
	handedOff                                 bool // the guard passed: the final ownership refusal point is behind
}

// checkpointed is the one staged shape read with immutable=1: a WAL header and
// no attested WAL. It has no sidecar at all until the runtime writes.
func (o *owner) checkpointed() bool { return o.walMode && !o.req.Stage.WALPresent }

// Lease is the owner's hold on the stage. Closing it releases the flock by
// closing the lock descriptor; the lock file is never unlinked or truncated.
// Close it after the runtime database and every worker have stopped.
type Lease struct{ o *owner }

// SidecarEffect reports what the inspection did to the derived -shm.
func (l *Lease) SidecarEffect() store.SidecarReport {
	if l == nil || l.o == nil {
		return store.SidecarReport{}
	}
	return l.o.report
}

// Close closes every pinned descriptor, the lock last, and reports any close
// failure as a sanitized error. It is safe to call twice.
func (l *Lease) Close() error {
	if l == nil || l.o == nil {
		return nil
	}
	if failed := l.o.closeAll(); failed {
		return &OwnershipError{Phase: "close", Detail: "descriptor", HoldKept: true, CleanupFailed: true}
	}
	return nil
}

func (o *owner) closeAll() (failed bool) {
	if o.closed {
		return false
	}
	o.closed = true
	for _, fd := range []int{o.mainFD, o.walFD, o.journalPin.fd, o.sentPin.fd, o.dbParent.fd, o.lockParent.fd, o.lockFD} {
		if fd > 0 {
			if err := closeDescriptor(fd); err != nil {
				failed = true
			}
		}
	}
	return failed
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validateOwnership(req OwnershipRequest) error {
	if req.Reference == nil {
		return ownRefuse("request", "reference")
	}
	if req.Recheck == nil {
		return ownRefuse("request", "recheck")
	}
	s := req.Stage
	if !s.HoldActive || s.SelectedGeneration == "" || s.HeldGeneration != s.SelectedGeneration {
		return ownRefuse("request", "generation")
	}
	if !hex64.MatchString(s.MainSHA256) || (s.WALPresent && !hex64.MatchString(s.WALSHA256)) || (!s.WALPresent && s.WALSHA256 != "") {
		return ownRefuse("request", "digest")
	}
	seen := map[string]bool{}
	for _, p := range []string{req.DBPath, req.LockPath, req.AccountLinkJournalPath, req.IdentitySentinelPath} {
		if !strings.HasPrefix(p, "/") || p == "/" || path.Clean(p) != p || seen[p] {
			return ownRefuse("request", "path")
		}
		seen[p] = true
	}
	for _, p := range []string{req.DBPath, req.LockPath} {
		if path.Dir(p) == p {
			return ownRefuse("request", "path")
		}
	}
	if req.Policy.AllowNonRoot {
		if uint32(unix.Geteuid()) != req.Policy.UID {
			return ownRefuse("request", "policy")
		}
	} else if unix.Geteuid() != 0 || req.Policy.UID != 0 || req.Policy.GID != 0 {
		return ownRefuse("request", "policy_root")
	}
	return nil
}

func (o *owner) ownerOK(uid uint32) bool {
	p := o.req.Policy
	if p.AllowNonRoot {
		return uid == p.UID
	}
	return uid == 0
}

func (o *owner) ancestorOK(st *unix.Stat_t) bool {
	p := o.req.Policy
	ok := st.Uid == 0 || o.ownerOK(st.Uid) || slices.Contains(p.AncestorUIDs, st.Uid)
	return ok && (st.Mode&0o022 == 0 || st.Mode&unix.S_ISVTX != 0)
}

// walkDir opens a directory one component at a time with O_NOFOLLOW from "/".
// Nothing is resolved through a symlink.
func (o *owner) walkDir(p string, strict bool) (dirPin, error) {
	cur, err := unix.Openat(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return dirPin{}, ownRefuse("path", "io")
	}
	var st unix.Stat_t
	if err := unix.Fstat(cur, &st); err != nil || !o.ancestorOK(&st) {
		_ = closeDescriptor(cur)
		return dirPin{}, ownRefuse("path", "unsafe")
	}
	parts := strings.Split(p[1:], "/")
	for i, part := range parts {
		next, err := unix.Openat(cur, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = closeDescriptor(cur)
		if err != nil {
			detail := "io"
			switch {
			case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
				detail = "unsafe"
			case errors.Is(err, unix.ENOENT):
				detail = "missing"
			}
			return dirPin{}, ownRefuse("path", detail)
		}
		cur = next
		if err := unix.Fstat(cur, &st); err != nil {
			_ = closeDescriptor(cur)
			return dirPin{}, ownRefuse("path", "io")
		}
		ok := o.ancestorOK(&st)
		if i == len(parts)-1 {
			ok = o.ownerOK(st.Uid) && (st.Mode&0o022 == 0 || (!strict && st.Mode&unix.S_ISVTX != 0))
		}
		if !ok {
			_ = closeDescriptor(cur)
			return dirPin{}, ownRefuse("path", "unsafe")
		}
	}
	return dirPin{fd: cur, path: p, strict: strict, id: fileIdent{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}}, nil
}

func leafStat(parent int, name string) (unix.Stat_t, error) {
	var st unix.Stat_t
	err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}

// acquireLock opens the stable lock inode without truncating it and takes the
// exclusive non-blocking flock on it.
func (o *owner) acquireLock() error {
	fd, err := unix.Openat(o.lockParent.fd, o.lockBase, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return ownRefuse("lock", "open")
	}
	o.lockFD = fd
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || !o.ownerOK(st.Uid) || st.Mode&0o022 != 0 {
		return ownRefuse("lock", "unsafe")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			return ownRefuse("lock", "busy")
		}
		return ownRefuse("lock", "flock")
	}
	o.lockID = fileIdent{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
	return o.checkLock()
}

// checkLock confirms the flocked inode is still the named entry. It compares
// identity, link count and permissions only: a contending shell redirection
// truncates the file, so size and modification time mean nothing.
func (o *owner) checkLock() error {
	named, err := leafStat(o.lockParent.fd, o.lockBase)
	if err != nil || (fileIdent{Dev: uint64(named.Dev), Ino: uint64(named.Ino)}) != o.lockID || named.Nlink != 1 ||
		named.Mode&unix.S_IFMT != unix.S_IFREG || named.Mode&0o022 != 0 || !o.ownerOK(named.Uid) {
		return ownRefuse("lock", "replaced")
	}
	return nil
}

// checkHolds refuses each of the five exact hold leaves: a leaf that is
// anything but absent, a dangling link and an unreadable parent all count.
func (o *owner) checkHolds() error {
	checks := []struct {
		parent int
		name   string
	}{
		{o.dbParent.fd, o.dbBase + ".osi-recovery"},
		{o.dbParent.fd, o.dbBase + ".legacy-device-fk-repair.lock"},
		{o.dbParent.fd, o.dbBase + ".legacy-device-fk-writer-hold"},
		{o.journalPin.fd, o.journalBase},
		{o.sentPin.fd, o.sentBase},
	}
	for _, c := range checks {
		_, err := leafStat(c.parent, c.name)
		switch {
		case err == nil:
			return ownRefuse("hold", "present")
		case !errors.Is(err, unix.ENOENT):
			return ownRefuse("hold", "unreadable")
		}
	}
	return nil
}

// pinMember opens one member with no-follow and non-blocking flags after an
// lstat shows a regular file, and checks its owner, link count and mode.
func (o *owner) pinMember(name string) (fd int, snap memberSnap, present bool, err error) {
	st, serr := leafStat(o.dbParent.fd, name)
	if errors.Is(serr, unix.ENOENT) {
		return -1, memberSnap{}, false, nil
	}
	if serr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return -1, memberSnap{}, true, ownRefuse("members", "unsafe")
	}
	fd, err = unix.Openat(o.dbParent.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, memberSnap{}, true, ownRefuse("members", "unsafe")
	}
	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil || fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Nlink != 1 ||
		!o.ownerOK(fst.Uid) || fst.Mode&0o022 != 0 || fst.Ino != st.Ino || fst.Dev != st.Dev {
		_ = closeDescriptor(fd)
		return -1, memberSnap{}, true, ownRefuse("members", "unsafe")
	}
	return fd, snapOf(&fst), true, nil
}

func hashDescriptor(ctx context.Context, fd int) (string, error) {
	h := sha256.New()
	buf := make([]byte, 1<<16)
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := unix.Pread(fd, buf, offset)
		if n > 0 {
			h.Write(buf[:n])
			offset += int64(n)
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return "", ownRefuse("members", "read")
		}
		if n == 0 {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
	}
}

// pinMembers pins the main file and the -wal, refuses what must not be there
// and compares both digests with the owner's claims.
func (o *owner) pinMembers(ctx context.Context) error {
	s := o.req.Stage
	sidecars := func() bool {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := leafStat(o.dbParent.fd, o.dbBase+suffix); !errors.Is(err, unix.ENOENT) {
				return true
			}
		}
		return false
	}
	fd, snap, present, err := o.pinMember(o.dbBase)
	if err != nil {
		return err
	}
	if !present {
		if sidecars() {
			return ownRefuse("members", "orphan_sidecar")
		}
		return ownRefuse("members", "missing")
	}
	o.mainFD, o.mainSnap = fd, snap
	if _, err := leafStat(o.dbParent.fd, o.dbBase+"-journal"); !errors.Is(err, unix.ENOENT) {
		return ownRefuse("members", "journal")
	}
	header := make([]byte, 100)
	if n, err := unix.Pread(o.mainFD, header, 0); err != nil || n != len(header) {
		return ownRefuse("members", "header")
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return ownRefuse("members", "header")
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		if s.WALPresent || sidecars() {
			return ownRefuse("members", "delete_with_wal")
		}
	case header[18] == 2 && header[19] == 2:
		o.walMode = true
		if !s.DisposableStage {
			return ownRefuse("members", "disposable_required")
		}
	default:
		return ownRefuse("members", "mode")
	}
	wfd, wsnap, wpresent, err := o.pinMember(o.dbBase + "-wal")
	if err != nil {
		return err
	}
	o.walFD, o.walSnap = wfd, wsnap
	if wpresent != s.WALPresent {
		return ownRefuse("members", "wal_claim")
	}
	if shm, err := leafStat(o.dbParent.fd, o.dbBase+"-shm"); err == nil {
		if shm.Mode&unix.S_IFMT != unix.S_IFREG || shm.Nlink != 1 || !o.ownerOK(shm.Uid) || shm.Mode&0o022 != 0 {
			return ownRefuse("members", "unsafe")
		}
		if o.checkpointed() {
			return ownRefuse("members", "shm_unexpected")
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return ownRefuse("members", "unsafe")
	}
	mainSum, err := hashDescriptor(ctx, o.mainFD)
	if err != nil {
		return err
	}
	if mainSum != s.MainSHA256 {
		return ownRefuse("members", "digest")
	}
	if wpresent {
		walSum, err := hashDescriptor(ctx, o.walFD)
		if err != nil {
			return err
		}
		if walSum != s.WALSHA256 {
			return ownRefuse("members", "digest")
		}
	}
	return nil
}

// verify re-walks every pinned directory, rechecks the lock, the members (their
// identity, size and times exactly), the five holds and the caller's Recheck.
// It runs before the writable open and as the guard inside it, never after the
// runtime may have written: the guard is the final ownership refusal point.
func (o *owner) verify(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, pin := range []dirPin{o.lockParent, o.dbParent, o.journalPin, o.sentPin} {
		again, err := o.walkDir(pin.path, pin.strict)
		if err != nil {
			return err
		}
		_ = closeDescriptor(again.fd)
		if again.id != pin.id {
			return ownRefuse("verify", "path_replaced")
		}
	}
	if err := o.checkLock(); err != nil {
		return err
	}
	if err := o.checkMember(o.dbBase, o.mainFD, o.mainSnap); err != nil {
		return err
	}
	if o.req.Stage.WALPresent {
		if err := o.checkMember(o.dbBase+"-wal", o.walFD, o.walSnap); err != nil {
			return err
		}
	} else if _, err := leafStat(o.dbParent.fd, o.dbBase+"-wal"); !errors.Is(err, unix.ENOENT) {
		// Any WAL absent from the attested set must remain absent until
		// the writable guard has completed.
		return ownRefuse("verify", "wal_appeared")
	}
	if o.checkpointed() {
		if _, err := leafStat(o.dbParent.fd, o.dbBase+"-shm"); !errors.Is(err, unix.ENOENT) {
			return ownRefuse("verify", "shm_appeared")
		}
	}
	if _, err := leafStat(o.dbParent.fd, o.dbBase+"-journal"); !errors.Is(err, unix.ENOENT) {
		return ownRefuse("verify", "journal")
	}
	if err := o.checkHolds(); err != nil {
		return err
	}
	if err := o.req.Recheck(ctx); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return ownRefuse("verify", "recheck")
	}
	return nil
}

func (o *owner) checkMember(name string, fd int, pinned memberSnap) error {
	named, err := leafStat(o.dbParent.fd, name)
	if err != nil || (fileIdent{Dev: uint64(named.Dev), Ino: uint64(named.Ino)}) != pinned.id {
		return ownRefuse("verify", "member_replaced")
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || snapOf(&st) != pinned {
		return ownRefuse("verify", "member_changed")
	}
	return nil
}

// inspect runs the strict preflight over the owned stage in one read
// transaction and checks the read did not touch the main file or the WAL. The
// caller holds the lock and has pinned and digested the members. It does not
// run PRAGMA integrity_check: that reads every page and would hold every start
// for the length of the file. Damage the identity reads do not see is the
// runtime's asynchronous quick_check to report (database_damaged), as on 0.9;
// the full integrity_check gates an imported card copy before it is published
// (PreflightImportedCopy).
func (o *owner) inspect(ctx context.Context) error {
	compare := func(ctx context.Context, tx *sql.Tx) error {
		snap, err := readSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		return snap.compare(o.ref)
	}
	var report store.SidecarReport
	var err error
	if o.checkpointed() {
		report, err = store.WithOwnedCheckpointedSnapshot(ctx, o.req.DBPath, compare)
	} else {
		report, err = store.WithOwnedWALSnapshot(ctx, o.req.DBPath, o.walMode, compare)
	}
	o.report = report
	if err != nil {
		return ownInspectError(ctx, err)
	}
	return nil
}

// inspectOwned runs read (the inspection) and keeps every member exact across
// it, with one exception. Running as root, SQLite fchowns the -wal it opens to
// its own owner, which moves the WAL's ctime even though nothing else changes.
// So for euid 0 and a claimed WAL only, the WAL's ctime may advance across
// this read and nothing else: the WAL must be unchanged right before the read
// (no earlier change is excused), its identity, size, mtime, link count,
// owner and mode must be unchanged after it, and its content is digested again
// through the pinned descriptor. Only then is the new ctime taken as the
// baseline, and every later check is exact again, ctime included. The main
// file and every other stage shape stay fully exact. A refusal from the read is
// confirmed by confirmRefusal.
func (o *owner) inspectOwned(ctx context.Context, euid int, read func(context.Context) error) error {
	settle := euid == 0 && o.req.Stage.WALPresent
	walNow := func() (memberSnap, error) {
		var st unix.Stat_t
		if err := unix.Fstat(o.walFD, &st); err != nil {
			return memberSnap{}, ownRefuse("verify", "member_changed")
		}
		return snapOf(&st), nil
	}
	if settle {
		if now, err := walNow(); err != nil || now != o.walSnap {
			return ownRefuse("verify", "member_changed")
		}
	}
	o.read = true
	if err := read(ctx); err != nil {
		return o.confirmRefusal(ctx, err)
	}
	if !settle {
		return nil
	}
	after, err := walNow()
	if err != nil {
		return err
	}
	same := after
	same.ctimeNs = o.walSnap.ctimeNs
	if same != o.walSnap || after.ctimeNs < o.walSnap.ctimeNs {
		return ownRefuse("verify", "member_changed")
	}
	sum, err := hashDescriptor(ctx, o.walFD)
	if err != nil {
		return err
	}
	if sum != o.req.Stage.WALSHA256 {
		return ownRefuse("verify", "digest")
	}
	o.walSnap.ctimeNs = after.ctimeNs
	return nil
}

// refusalDigestTimeout bounds confirmRefusal's re-digest, which runs without
// the caller's cancellation.
const refusalDigestTimeout = 2 * time.Minute

// confirmRefusal re-digests the main file and any claimed WAL through the
// pinned descriptors after any refusal once the inspection read has started:
// an inspection finding (ledger, legacy catalog, catalog, stamps), a
// cancellation during or after the read, and every later refusal up to and
// including the guard. The read returns its finding without comparing the
// members afterwards, so a write under the read would otherwise be reported
// as a finding about the claimed stage. The digest runs under
// context.WithoutCancel with its own bound, so a cancelled start still
// confirms the stage; a digest that cannot
// complete refuses as verify/redigest. A digest that no longer matches its
// claim refuses as verify/digest; otherwise the original refusal stands
// unchanged. The one documented exception is what SQLite itself may do during
// the read: create or update the derived -shm and, as root, advance the WAL
// ctime. Neither is content, and the refusal keeps the hold either way.
func (o *owner) confirmRefusal(ctx context.Context, refusal error) error {
	o.confirmed = true
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalDigestTimeout)
	defer cancel()
	unchanged := func(fd int, claim string) error {
		sum, err := hashDescriptor(dctx, fd)
		if err != nil {
			return ownRefuse("verify", "redigest")
		}
		if sum != claim {
			return ownRefuse("verify", "digest")
		}
		return nil
	}
	if err := unchanged(o.mainFD, o.req.Stage.MainSHA256); err != nil {
		return err
	}
	if o.req.Stage.WALPresent {
		if err := unchanged(o.walFD, o.req.Stage.WALSHA256); err != nil {
			return err
		}
	}
	return refusal
}

func ownInspectError(ctx context.Context, err error) error {
	var oe *OwnershipError
	if errors.As(err, &oe) {
		return err
	}
	var pe *PreflightError
	if errors.As(err, &pe) {
		return ownRefuse("inspect", string(pe.Category)+"/"+pe.Detail)
	}
	var se *store.SnapshotError
	if errors.As(err, &se) {
		return ownRefuse("inspect", "snapshot/"+se.Category)
	}
	if cerr := ctx.Err(); cerr != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ownRefuse("cancel", "context")
	}
	return ownRefuse("inspect", "read")
}

// AcquireAndHandoff takes the lock, checks the holds, pins and hashes the
// staged set, inspects it against the reference, then hands the same path to
// openWritable, which receives a post-connect guard to run after the writable
// connection exists and before any SQL that can write (before synchronous,
// WAL, health, sessions, timers). The guard repeats the exact identity,
// member, hold and Recheck checks and is the final ownership refusal point:
// once it has passed nothing here refuses ownership again, and a later
// openWritable error is reported as open/after_guard, because the runtime may
// already have written. An openWritable that returns without a passing guard
// is refused as open/guard. Every refusal after the inspection read has
// started is confirmed by confirmRefusal, which reports changed main or WAL
// bytes as verify/digest. Any failure closes the writable resources through
// closeWritable (even when openWritable also returned an error), then
// re-digests, closes every descriptor and returns a sanitized error that keeps
// the hold. On success the returned Lease keeps the flock; close it after the
// database and workers have stopped.
func AcquireAndHandoff(ctx context.Context, req OwnershipRequest, openWritable func(ctx context.Context, dbPath string, postConnect func(context.Context) error) error, closeWritable func() error) (*Lease, error) {
	if openWritable == nil || closeWritable == nil {
		return nil, ownRefuse("request", "callbacks")
	}
	if err := validateOwnership(req); err != nil {
		return nil, err
	}
	o := &owner{req: req, ref: req.Reference.clone(), lockFD: -1, mainFD: -1, walFD: -1,
		dbBase: path.Base(req.DBPath), lockBase: path.Base(req.LockPath),
		journalBase: path.Base(req.AccountLinkJournalPath), sentBase: path.Base(req.IdentitySentinelPath)}
	opened := false
	fail := func(err error) (*Lease, error) {
		cleanupFailed := false
		if opened {
			if cerr := closeWritable(); cerr != nil {
				cleanupFailed = true
			}
		}
		switch {
		case o.handedOff:
			// Past the final refusal point the runtime may have written:
			// an open failure, never an ownership refusal or a digest.
			err = &OwnershipError{Phase: "open", Detail: "after_guard", HoldKept: true}
		case o.read && !o.confirmed:
			err = o.confirmRefusal(ctx, err)
		}
		if o.closeAll() {
			cleanupFailed = true
		}
		return nil, finishOwnershipError(ctx, err, cleanupFailed)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	var err error
	if o.lockParent, err = o.walkDir(path.Dir(req.LockPath), false); err != nil {
		return fail(err)
	}
	if o.dbParent, err = o.walkDir(path.Dir(req.DBPath), true); err != nil {
		return fail(err)
	}
	if o.journalPin, err = o.walkDir(path.Dir(req.AccountLinkJournalPath), false); err != nil {
		return fail(err)
	}
	if o.sentPin, err = o.walkDir(path.Dir(req.IdentitySentinelPath), false); err != nil {
		return fail(err)
	}
	if err := o.acquireLock(); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := o.checkHolds(); err != nil {
		return fail(err)
	}
	if err := req.Recheck(ctx); err != nil {
		return fail(recheckFailure(ctx))
	}
	if err := o.pinMembers(ctx); err != nil {
		return fail(err)
	}
	if err := o.inspectOwned(ctx, unix.Geteuid(), o.inspect); err != nil {
		return fail(err)
	}
	if err := o.verify(ctx); err != nil {
		return fail(err)
	}
	opened = true
	guard := func(ctx context.Context) error {
		if err := o.verify(ctx); err != nil {
			return err
		}
		o.handedOff = true
		return nil
	}
	if err := openWritable(ctx, req.DBPath, guard); err != nil {
		return fail(err)
	}
	if !o.handedOff {
		return fail(ownRefuse("open", "guard"))
	}
	return &Lease{o: o}, nil
}

func recheckFailure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ownRefuse("verify", "recheck")
}

// finishOwnershipError turns any error into a sanitized OwnershipError.
func finishOwnershipError(ctx context.Context, err error, cleanupFailed bool) error {
	var oe *OwnershipError
	if !errors.As(err, &oe) {
		var pe *PreflightError
		switch {
		case errors.As(err, &pe):
			oe = &OwnershipError{Phase: "open", Detail: string(pe.Category) + "/" + pe.Detail, HoldKept: true}
		case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			oe = &OwnershipError{Phase: "cancel", Detail: "context", HoldKept: true}
		default:
			oe = &OwnershipError{Phase: "open", Detail: "writable", HoldKept: true}
		}
	}
	out := *oe
	out.HoldKept = true
	out.CleanupFailed = oe.CleanupFailed || cleanupFailed
	return &out
}
