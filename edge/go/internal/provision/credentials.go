//go:build linux

package provision

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Private credential module for the key-only import and fresh paths.
//
// A session pins the target directory and a generation-owned work directory,
// takes the work directory's lock, mints one API key through an injected CLI
// at most once per generation, keeps the key as a private candidate, and later
// publishes it into the node-red environment file.
//
// Serialisation is cooperative: the lock and the directory checks keep this
// module's callers apart. A writer that ignores them can still change the
// target between the last snapshot check and the rename; Linux has no
// compare-and-swap rename. Absent-file publication uses link, which fails
// atomically if the name exists.
//
// The claim and candidate are local recovery state, not provenance of the
// card and not a durable outer hold. The module never deletes, revokes or
// repairs durable state; it removes only temporary stages it created itself.

const (
	phaseValidate = "validate"
	phaseMetadata = "metadata"
	phaseRead     = "read"
	phaseDecode   = "decode"
	phaseClaim    = "claim"
	phaseIssue    = "issue"
	phaseStage    = "stage"
	phasePublish  = "publish"
	phaseFlush    = "flush"
	phaseVerify   = "verify"
	phaseAuth     = "auth"
	phaseCleanup  = "cleanup"
	phaseLock     = "lock"
)

const (
	reasonUnsupportedMode     = "unsupported_mode"
	reasonHoldInvalid         = "hold_invalid"
	reasonPathInvalid         = "path_invalid"
	reasonRootRequired        = "root_required"
	reasonNilSeam             = "nil_seam"
	reasonBusy                = "busy"
	reasonUnsafeEntry         = "unsafe_entry"
	reasonUnsafeMetadata      = "unsafe_metadata"
	reasonUnsafePath          = "unsafe_path"
	reasonPathMissing         = "path_missing"
	reasonRequiredFileMissing = "required_file_missing"
	reasonUnexpectedExisting  = "unexpected_existing_file"
	reasonOwnedKeyMissing     = "owned_key_missing"
	reasonTooLarge            = "too_large"
	reasonSnapshotChanged     = "snapshot_changed"
	reasonByteCountMismatch   = "byte_count_mismatch"
	reasonByteContentMismatch = "byte_content_mismatch"
	reasonShortWrite          = "short_write"
	reasonStageChanged        = "stage_changed"
	reasonAlreadyExists       = "already_exists"
	reasonOSError             = "os_error"
	reasonIssuanceUncertain   = "issuance_uncertain"
	reasonOrphanCandidate     = "orphan_candidate"
	reasonClaimInvalid        = "claim_invalid"
	reasonClaimMismatch       = "claim_mismatch"
	reasonCandidateInvalid    = "candidate_invalid"
	reasonCLIFailed           = "cli_failed"
	reasonCLIOutputLimit      = "cli_output_limit"
	reasonAuthFailed          = "auth_failed"
	reasonNotPrepared         = "not_prepared"
	reasonBackupUnsafe        = "backup_unsafe"
	reasonCleanupFailed       = "cleanup_failed"
)

const (
	issuanceNone      = "none"
	issuanceUncertain = "uncertain"
	issuanceCandidate = "candidate"
	issuanceReady     = "ready"
)

const (
	claimFileName          = "mint.claim"
	candidateFileName      = "mint.candidate"
	candidateStageName     = "mint.candidate.stage"
	backupSuffix           = ".pre-gen2"
	credentialCLIOutputMax = 64 << 10
	credentialGenMax       = 128
)

// The CLI is run with exactly this argument vector, copied for every call.
var credentialCLIArgv = [...]string{"chirpstack", "-c", "/var/etc/chirpstack", "create-api-key", "--name", "osi-nodered"}

// credentialError is the only error this module returns. Its fields are
// fixed words, a small allowlist of OS error names and counters. It keeps no
// cause, no path, no argument, no output and no byte of any credential, and
// has no Unwrap.
type credentialError struct {
	Phase           string
	Reason          string
	OSCode          string
	ExitCode        int
	Issuance        string
	Published       bool
	Publication     string
	LinkCount       int
	StagingLeftover bool
	CleanupErrors   []credentialCleanupError
}

type credentialCleanupError struct {
	Phase, Reason, OSCode string
}

func (e *credentialError) Error() string {
	return "credentials: phase=" + e.Phase + " reason=" + e.Reason + " os=" + e.OSCode +
		" exit=" + strconv.Itoa(e.ExitCode) + " issuance=" + e.Issuance +
		" published=" + strconv.FormatBool(e.Published) + " publication=" + e.Publication +
		" cleanup=" + strconv.Itoa(len(e.CleanupErrors))
}

func newCredentialError(phase, reason string, cause error) *credentialError {
	return &credentialError{Phase: phase, Reason: reason, OSCode: credentialOSCode(cause), Issuance: issuanceNone}
}

func cleanupRecord(phase, reason string, cause error) credentialCleanupError {
	return credentialCleanupError{Phase: phase, Reason: reason, OSCode: credentialOSCode(cause)}
}

// credentialOSCode names an OS error from a fixed list; anything else, and
// any non-OS error, is the generic IO_FAILED, never its text.
func credentialOSCode(err error) string {
	if err == nil {
		return ""
	}
	var en unix.Errno
	if errors.As(err, &en) {
		switch en {
		case unix.EACCES:
			return "EACCES"
		case unix.EPERM:
			return "EPERM"
		case unix.ENOENT:
			return "ENOENT"
		case unix.ELOOP:
			return "ELOOP"
		case unix.EEXIST:
			return "EEXIST"
		case unix.ENOTDIR:
			return "ENOTDIR"
		case unix.EISDIR:
			return "EISDIR"
		case unix.EMFILE:
			return "EMFILE"
		case unix.ENFILE:
			return "ENFILE"
		case unix.ENOMEM:
			return "ENOMEM"
		case unix.ENOSPC:
			return "ENOSPC"
		case unix.EDQUOT:
			return "EDQUOT"
		case unix.EROFS:
			return "EROFS"
		case unix.EIO:
			return "EIO"
		case unix.EBADF:
			return "EBADF"
		case unix.EINVAL:
			return "EINVAL"
		case unix.ENOTEMPTY:
			return "ENOTEMPTY"
		case unix.EXDEV:
			return "EXDEV"
		case unix.EINTR:
			return "EINTR"
		case unix.ENOSYS:
			return "ENOSYS"
		case unix.EAGAIN:
			return "EWOULDBLOCK"
		}
	}
	return "IO_FAILED"
}

func credentialReason(err error) string {
	var ce *credentialError
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

// credentialCLI runs the fixed command. It must not use a shell, must write
// only to the two sinks it is given, and returns the process exit status.
type credentialCLI func(ctx context.Context, argv []string, stdout, stderr io.Writer) (exitCode int, err error)

// credentialAuth proves a token works against the destination at endpoint.
type credentialAuth func(ctx context.Context, endpoint, token string) error

type credentialConfig struct {
	Mode               Mode
	SelectedGeneration string
	HeldGeneration     string
	HoldActive         bool
	LocalEndpoint      string
	TargetPath         string
	WorkDir            string
	RunCLI             credentialCLI
	AuthCheck          credentialAuth
	InheritedEnv       map[string]string

	policy *fsPolicy
	ops    *fsOps
}

func safeText(value string, max int) bool {
	return credentialSafeValue(value) && len(value) <= max
}

func (c credentialConfig) validate() error {
	if c.Mode != ModeImportKeyOnly && c.Mode != ModeFresh {
		return newCredentialError(phaseValidate, reasonUnsupportedMode, nil)
	}
	if !safeText(c.SelectedGeneration, credentialGenMax) || c.HeldGeneration != c.SelectedGeneration || !c.HoldActive {
		return newCredentialError(phaseValidate, reasonHoldInvalid, nil)
	}
	if !validateLoopbackEndpoint(c.LocalEndpoint) {
		return newCredentialError(phaseValidate, reasonEndpointInvalid, nil)
	}
	if c.RunCLI == nil || c.AuthCheck == nil {
		return newCredentialError(phaseValidate, reasonNilSeam, nil)
	}
	for _, p := range []string{c.TargetPath, c.WorkDir} {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" {
			return newCredentialError(phaseValidate, reasonPathInvalid, nil)
		}
	}
	if !safeText(path.Base(c.TargetPath), 200) || c.WorkDir == c.TargetPath || c.WorkDir == path.Dir(c.TargetPath) {
		return newCredentialError(phaseValidate, reasonPathInvalid, nil)
	}
	return nil
}

// credentialClaim is the fixed recovery record written before the CLI runs.
// It holds no secret. Snapshot and Masked identify the target as it was
// preflighted, so a restart can tell an unchanged target from an unrelated
// change and from its own earlier publication.
type credentialClaim struct {
	Generation, Mode, Endpoint string
	TargetDirDev, TargetDirIno uint64
	TargetName                 string
	Snapshot, Masked           string
}

func (c credentialClaim) encode() []byte {
	return []byte("generation=" + c.Generation + "\nmode=" + c.Mode + "\nendpoint=" + c.Endpoint +
		"\ntarget_dir_dev=" + strconv.FormatUint(c.TargetDirDev, 10) +
		"\ntarget_dir_ino=" + strconv.FormatUint(c.TargetDirIno, 10) +
		"\ntarget_name=" + c.TargetName + "\nsnapshot=" + c.Snapshot + "\nmasked=" + c.Masked + "\n")
}

// decodeCredentialClaim accepts only the exact bytes encode would produce.
func decodeCredentialClaim(data []byte) (credentialClaim, bool) {
	lines := strings.Split(string(data), "\n")
	if len(lines) != 9 || lines[8] != "" {
		return credentialClaim{}, false
	}
	keys := [...]string{"generation", "mode", "endpoint", "target_dir_dev", "target_dir_ino", "target_name", "snapshot", "masked"}
	var v [8]string
	for i, key := range keys {
		if !strings.HasPrefix(lines[i], key+"=") {
			return credentialClaim{}, false
		}
		v[i] = strings.TrimPrefix(lines[i], key+"=")
	}
	dev, errDev := strconv.ParseUint(v[3], 10, 64)
	ino, errIno := strconv.ParseUint(v[4], 10, 64)
	if errDev != nil || errIno != nil {
		return credentialClaim{}, false
	}
	claim := credentialClaim{Generation: v[0], Mode: v[1], Endpoint: v[2], TargetDirDev: dev, TargetDirIno: ino, TargetName: v[5], Snapshot: v[6], Masked: v[7]}
	if !bytes.Equal(claim.encode(), data) {
		return credentialClaim{}, false
	}
	return claim, true
}

func decodeCredentialCandidate(data []byte) (credentialClaim, string, bool) {
	if len(data) < 2 || data[len(data)-1] != '\n' {
		return credentialClaim{}, "", false
	}
	cut := bytes.LastIndexByte(data[:len(data)-1], '\n') + 1
	last := string(data[cut : len(data)-1])
	if !strings.HasPrefix(last, "token=") {
		return credentialClaim{}, "", false
	}
	token := strings.TrimPrefix(last, "token=")
	claim, ok := decodeCredentialClaim(data[:cut])
	if !ok || !credentialSafeValue(token) {
		return credentialClaim{}, "", false
	}
	return claim, token, true
}

type credentialSession struct {
	cfg      credentialConfig
	ops      *fsOps
	pol      fsPolicy
	targetFD int
	workFD   int
	targetID fileID
	name     string
	claim    credentialClaim

	token       string
	issuance    string
	published   bool
	publication string
	cleanup     []credentialCleanupError
	closed      bool
}

// openCredentialSession validates the explicit configuration, pins the
// target parent and the generation work directory, and takes the work
// directory's exclusive lock without waiting. It reads and writes nothing else.
func openCredentialSession(cfg credentialConfig) (*credentialSession, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	pol := productionFSPolicy()
	if cfg.policy != nil {
		pol = *cfg.policy
	}
	ops := cfg.ops
	if ops == nil {
		ops = newFSOps()
	}
	if pol.RequireRoot && unix.Geteuid() != 0 {
		return nil, newCredentialError(phaseValidate, reasonRootRequired, nil)
	}
	targetFD, targetSnap, err := openPinnedDir(ops, pol, path.Dir(cfg.TargetPath), dirTargetParent)
	if err != nil {
		return nil, err
	}
	workFD, workSnap, err := openPinnedDir(ops, pol, cfg.WorkDir, dirWork)
	if err != nil {
		_ = ops.Close(targetFD)
		return nil, err
	}
	if targetSnap.ID == workSnap.ID {
		_ = ops.Close(workFD)
		_ = ops.Close(targetFD)
		return nil, newCredentialError(phaseValidate, reasonPathInvalid, nil)
	}
	if err := unix.Flock(workFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = ops.Close(workFD)
		_ = ops.Close(targetFD)
		reason := reasonOSError
		if errors.Is(err, unix.EAGAIN) {
			reason = reasonBusy
		}
		return nil, newCredentialError(phaseLock, reason, err)
	}
	return &credentialSession{
		cfg: cfg, ops: ops, pol: pol, targetFD: targetFD, workFD: workFD,
		targetID: targetSnap.ID, name: path.Base(cfg.TargetPath), issuance: issuanceNone,
	}, nil
}

// stamp turns any failure into a credentialError carrying the session's
// current issuance and publication state and its cleanup diagnostics.
func (s *credentialSession) stamp(err error) error {
	var ce *credentialError
	if !errors.As(err, &ce) {
		ce = newCredentialError(phaseValidate, reasonOSError, nil)
	}
	ce.Issuance = s.issuance
	ce.Published = s.published
	ce.Publication = s.publication
	ce.CleanupErrors = append([]credentialCleanupError(nil), s.cleanup...)
	return ce
}

// Close releases the descriptors and with them the lock. The claim, the
// candidate and any published file stay where they are.
func (s *credentialSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var first error
	for _, fd := range []int{s.workFD, s.targetFD} {
		if err := s.ops.Close(fd); err != nil && first == nil {
			first = newCredentialError(phaseCleanup, reasonOSError, err)
		}
	}
	if first != nil {
		return s.stamp(first)
	}
	return nil
}

type credentialSink struct {
	buf  bytes.Buffer
	over bool
}

func (w *credentialSink) Write(p []byte) (int, error) {
	room := credentialCLIOutputMax - w.buf.Len()
	if len(p) > room {
		w.over = true
		w.buf.Write(p[:room])
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func (s *credentialSession) readWork(name string) ([]byte, bool, error) {
	res, err := readSecureFile(s.ops, s.pol, s.workFD, name, credentialMaxPrivate)
	if err != nil {
		if credentialReason(err) == reasonRequiredFileMissing {
			return nil, false, nil
		}
		return nil, false, err
	}
	return res.Data, true, nil
}

// checkBackup refuses a present .pre-gen2 that is not a private regular
// single-link file, without opening or changing it.
func (s *credentialSession) checkBackup() error {
	var st unix.Stat_t
	if err := unix.Fstatat(s.targetFD, s.name+backupSuffix, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return newCredentialError(phaseMetadata, reasonOSError, err)
	}
	if err := checkRegularSingle(s.ops, s.targetFD, s.name+backupSuffix, &st); err != nil {
		var ce *credentialError
		if errors.As(err, &ce) {
			ce.Reason = reasonBackupUnsafe
		}
		return err
	}
	if st.Uid != s.pol.UID || st.Gid != s.pol.GID || st.Mode&0o7777 != credentialFileMode {
		return newCredentialError(phaseMetadata, reasonBackupUnsafe, nil)
	}
	return nil
}

// preflightTarget checks everything that can be checked before a key is
// minted and returns the snapshot hashes the claim will carry.
func (s *credentialSession) preflightTarget() (snapshot, masked string, err error) {
	if err := s.checkBackup(); err != nil {
		return "", "", err
	}
	if s.cfg.Mode == ModeFresh {
		for _, key := range credentialOwnedKeys {
			if s.cfg.InheritedEnv[key] != "" {
				return "", "", newCredentialError(phaseDecode, reasonInheritedConflict, nil)
			}
		}
		var st unix.Stat_t
		switch err := unix.Fstatat(s.targetFD, s.name, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case err == nil:
			return "", "", newCredentialError(phaseValidate, reasonUnexpectedExisting, nil)
		case !errors.Is(err, unix.ENOENT):
			return "", "", newCredentialError(phaseMetadata, reasonOSError, err)
		}
		return "absent", "-", nil
	}
	res, err := s.readTarget()
	if err != nil {
		return "", "", err
	}
	return credentialSum(res.res.Data), credentialMaskedSum(res.res.Data, res.key), nil
}

type targetRead struct {
	res secureRead
	key credentialEnvValue
}

// readTarget reads the existing environment file safely and requires exactly
// one API key line in an unambiguous file.
func (s *credentialSession) readTarget() (targetRead, error) {
	res, err := readSecureFile(s.ops, s.pol, s.targetFD, s.name, credentialMaxEnv)
	if err != nil {
		return targetRead{}, err
	}
	env, reason := parseCredentialEnv(res.Data, s.cfg.InheritedEnv)
	if reason != "" {
		return targetRead{}, newCredentialError(phaseDecode, reason, nil)
	}
	key, ok := env.owned[credentialKeyAPIKey]
	if !ok {
		return targetRead{}, newCredentialError(phaseDecode, reasonOwnedKeyMissing, nil)
	}
	return targetRead{res: res, key: key}, nil
}

func (s *credentialSession) authenticate(ctx context.Context, token string) error {
	s.issuance = issuanceCandidate
	if err := s.cfg.AuthCheck(ctx, s.cfg.LocalEndpoint, token); err != nil {
		return s.stamp(newCredentialError(phaseAuth, reasonAuthFailed, nil))
	}
	s.token = token
	s.issuance = issuanceReady
	return nil
}

// prepareCandidate makes sure the generation has one authenticated candidate
// key. The first call mints it: preflight, durable exclusive claim, then the
// CLI once. Any later call, including one from a fresh process, reuses the
// durable candidate and never runs the CLI. A claim without a verified
// candidate is issuance_uncertain and is never resolved here.
func (s *credentialSession) prepareCandidate(ctx context.Context) error {
	if s.token != "" {
		return nil
	}
	claimData, claimPresent, err := s.readWork(claimFileName)
	if err != nil {
		s.issuance = issuanceUncertain
		return s.stamp(err)
	}
	candData, candPresent, err := s.readWork(candidateFileName)
	if err != nil {
		s.issuance = issuanceUncertain
		return s.stamp(err)
	}
	switch {
	case !claimPresent && candPresent:
		s.issuance = issuanceUncertain
		return s.stamp(newCredentialError(phaseClaim, reasonOrphanCandidate, nil))
	case !claimPresent:
		return s.mint(ctx)
	}
	s.issuance = issuanceUncertain
	claim, ok := decodeCredentialClaim(claimData)
	if !ok {
		return s.stamp(newCredentialError(phaseClaim, reasonClaimInvalid, nil))
	}
	if claim.Generation != s.cfg.SelectedGeneration || claim.Mode != string(s.cfg.Mode) || claim.Endpoint != s.cfg.LocalEndpoint ||
		claim.TargetDirDev != s.targetID.Dev || claim.TargetDirIno != s.targetID.Ino || claim.TargetName != s.name {
		return s.stamp(newCredentialError(phaseClaim, reasonClaimMismatch, nil))
	}
	if !candPresent {
		return s.stamp(newCredentialError(phaseClaim, reasonIssuanceUncertain, nil))
	}
	candClaim, token, ok := decodeCredentialCandidate(candData)
	if !ok || candClaim != claim {
		return s.stamp(newCredentialError(phaseClaim, reasonCandidateInvalid, nil))
	}
	s.claim = claim
	return s.authenticate(ctx, token)
}

func (s *credentialSession) mint(ctx context.Context) error {
	snapshot, masked, err := s.preflightTarget()
	if err != nil {
		return s.stamp(err)
	}
	claim := credentialClaim{
		Generation: s.cfg.SelectedGeneration, Mode: string(s.cfg.Mode), Endpoint: s.cfg.LocalEndpoint,
		TargetDirDev: s.targetID.Dev, TargetDirIno: s.targetID.Ino, TargetName: s.name,
		Snapshot: snapshot, Masked: masked,
	}
	if _, err := writeNewPrivateFile(s.ops, s.pol, s.workFD, claimFileName, claim.encode(), phaseClaim, &s.cleanup); err != nil {
		if credentialReason(err) == reasonAlreadyExists || len(s.cleanup) > 0 {
			s.issuance = issuanceUncertain
		}
		return s.stamp(err)
	}
	if err := s.ops.Fsync(s.workFD); err != nil {
		return s.stamp(newCredentialError(phaseFlush, reasonOSError, err))
	}
	s.claim = claim

	// From here a key may exist that this process never saw.
	s.issuance = issuanceUncertain
	var stdout, stderr credentialSink
	argv := append([]string(nil), credentialCLIArgv[:]...)
	exit, runErr := s.cfg.RunCLI(ctx, argv, &stdout, &stderr)
	if runErr != nil || exit != 0 {
		ce := newCredentialError(phaseIssue, reasonCLIFailed, nil)
		if exit >= 1 && exit <= 255 {
			ce.ExitCode = exit
		}
		return s.stamp(ce)
	}
	if stdout.over || stderr.over {
		return s.stamp(newCredentialError(phaseIssue, reasonCLIOutputLimit, nil))
	}
	token, reason := parseCredentialToken(stdout.buf.Bytes())
	if reason != "" {
		return s.stamp(newCredentialError(phaseIssue, reason, nil))
	}
	if err := s.writeCandidate(claim, token); err != nil {
		return s.stamp(err)
	}
	return s.authenticate(ctx, token)
}

func (s *credentialSession) writeCandidate(claim credentialClaim, token string) error {
	content := append(claim.encode(), []byte("token="+token+"\n")...)
	snap, err := writeNewPrivateFile(s.ops, s.pol, s.workFD, candidateStageName, content, phaseStage, &s.cleanup)
	if err != nil {
		return err
	}
	if err := s.ops.Renameat(s.workFD, candidateStageName, s.workFD, candidateFileName); err != nil {
		unlinkOwned(s.ops, s.workFD, candidateStageName, snap.ID, &s.cleanup)
		return newCredentialError(phasePublish, reasonOSError, err)
	}
	if err := s.ops.Fsync(s.workFD); err != nil {
		return newCredentialError(phaseFlush, reasonOSError, err)
	}
	res, err := readSecureFile(s.ops, s.pol, s.workFD, candidateFileName, credentialMaxPrivate)
	if err != nil {
		return err
	}
	if res.Snap.ID != snap.ID || !bytes.Equal(res.Data, content) {
		return newCredentialError(phaseVerify, reasonByteContentMismatch, nil)
	}
	return nil
}

// credentialPublishInput carries what a fresh publication needs from the
// caller's reconciliation: the thirteen slot mappings. Import ignores it.
type credentialPublishInput struct {
	Applications expectedApplicationSlots
	Profiles     expectedProfileSlots
}

const (
	publishedLink   = "link"
	publishedRename = "rename"
	publishedResume = "resume"
)

// publish writes the authenticated candidate into the environment file and
// reports how: "link" for a new file, "rename" for a replaced one, "resume"
// when the live file already holds this generation's output. It never mints.
func (s *credentialSession) publish(ctx context.Context, in credentialPublishInput) (string, error) {
	if s.token == "" {
		return "", s.stamp(newCredentialError(phaseValidate, reasonNotPrepared, nil))
	}
	// A resumed candidate must not bypass current startup-env precedence.
	for _, key := range credentialOwnedKeys {
		if s.cfg.InheritedEnv[key] != "" {
			return "", s.stamp(newCredentialError(phaseDecode, reasonInheritedConflict, nil))
		}
	}
	if err := s.checkBackup(); err != nil {
		return "", s.stamp(err)
	}
	var kind string
	var err error
	if s.cfg.Mode == ModeFresh {
		kind, err = s.publishFresh(in)
	} else {
		kind, err = s.publishImport()
	}
	if err != nil {
		return "", s.stamp(err)
	}
	if len(s.cleanup) > 0 {
		return kind, s.stamp(newCredentialError(phaseCleanup, reasonCleanupFailed, nil))
	}
	return kind, nil
}

func (s *credentialSession) publishImport() (string, error) {
	live, err := s.readTarget()
	if err != nil {
		return "", err
	}
	data := live.res.Data
	switch {
	case credentialSum(data) == s.claim.Snapshot:
		content := credentialReplaceValue(data, live.key, s.token)
		return s.publishBytes(content, &live.res)
	case credentialMaskedSum(data, live.key) == s.claim.Masked && live.key.Value == s.token:
		return s.resume()
	}
	return "", newCredentialError(phaseVerify, reasonSnapshotChanged, nil)
}

func (s *credentialSession) publishFresh(in credentialPublishInput) (string, error) {
	content, reason := renderFreshCredentialEnv(s.cfg.LocalEndpoint, s.token, in.Applications, in.Profiles)
	if reason != "" {
		return "", newCredentialError(phaseEncode(reason), reason, nil)
	}
	var st unix.Stat_t
	err := unix.Fstatat(s.targetFD, s.name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		res, rerr := readSecureFile(s.ops, s.pol, s.targetFD, s.name, credentialMaxEnv)
		if rerr != nil {
			return "", rerr
		}
		if !bytes.Equal(res.Data, content) {
			return "", newCredentialError(phaseValidate, reasonUnexpectedExisting, nil)
		}
		return s.resume()
	case errors.Is(err, unix.ENOENT):
		return s.publishBytes(content, nil)
	}
	return "", newCredentialError(phaseMetadata, reasonOSError, err)
}

func phaseEncode(reason string) string {
	if reason == reasonValueInvalid {
		return phaseValidate
	}
	return phaseDecode
}

// resume recognises output this generation already published and finishes the
// directory flush that may not have happened.
func (s *credentialSession) resume() (string, error) {
	s.published = true
	s.publication = publishedResume
	if err := s.ops.Fsync(s.targetFD); err != nil {
		return "", newCredentialError(phaseFlush, reasonOSError, err)
	}
	return publishedResume, nil
}

type credentialStage struct {
	name     string
	dirFD    int
	dirID    fileID
	haveDir  bool
	fileID   fileID
	haveFile bool
}

func (s *credentialSession) createStage() (credentialStage, error) {
	var st credentialStage
	for attempt := 0; attempt < 5; attempt++ {
		var suffix [4]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return st, newCredentialError(phaseStage, reasonOSError, nil)
		}
		name := "." + s.name + ".tmp-" + hex.EncodeToString(suffix[:])
		err := s.ops.Mkdirat(s.targetFD, name, credentialDirMode)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return st, newCredentialError(phaseStage, reasonOSError, err)
		}
		st.name, st.haveDir = name, true
		break
	}
	if !st.haveDir {
		return st, newCredentialError(phaseStage, reasonAlreadyExists, nil)
	}
	fd, err := s.ops.Openat(s.targetFD, st.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return st, newCredentialError(phaseStage, reasonOSError, err)
	}
	st.dirFD = fd
	var opened, named unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return st, newCredentialError(phaseStage, reasonOSError, err)
	}
	if err := unix.Fstatat(s.targetFD, st.name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return st, newCredentialError(phaseStage, reasonOSError, err)
	}
	st.dirID = fileID{Dev: uint64(opened.Dev), Ino: uint64(opened.Ino)}
	if opened.Dev != named.Dev || opened.Ino != named.Ino {
		return st, newCredentialError(phaseStage, reasonStageChanged, nil)
	}
	if err := s.ops.Fchmod(fd, credentialDirMode); err != nil {
		return st, newCredentialError(phaseStage, reasonOSError, err)
	}
	if opened.Uid != s.pol.UID || opened.Gid != s.pol.GID {
		if err := s.ops.Fchown(fd, int(s.pol.UID), int(s.pol.GID)); err != nil {
			return st, newCredentialError(phaseStage, reasonOSError, err)
		}
	}
	if err := unix.Fstat(fd, &opened); err != nil {
		return st, newCredentialError(phaseStage, reasonOSError, err)
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFDIR || opened.Uid != s.pol.UID || opened.Gid != s.pol.GID || opened.Mode&0o7777 != credentialDirMode {
		return st, newCredentialError(phaseStage, reasonStageChanged, nil)
	}
	return st, nil
}

// publishBytes stages content privately inside the target directory, checks
// and flushes it, revalidates the starting snapshot, publishes it (link for a
// missing target, rename over the captured one), reopens and verifies the
// named file, and flushes the directory. After the link or rename every
// failure is reported as published.
func (s *credentialSession) publishBytes(content []byte, existing *secureRead) (string, error) {
	st, primary := s.createStage()
	kind := ""
	if primary == nil {
		kind, primary = s.stageAndPublish(&st, content, existing)
	}
	s.cleanStage(&st)
	if primary != nil {
		return "", primary
	}
	return kind, nil
}

func (s *credentialSession) stageAndPublish(st *credentialStage, content []byte, existing *secureRead) (string, error) {
	snap, err := writeNewPrivateFile(s.ops, s.pol, st.dirFD, "env", content, phaseStage, &s.cleanup)
	if err != nil {
		return "", err
	}
	st.fileID, st.haveFile = snap.ID, true
	if err := s.ops.Fsync(st.dirFD); err != nil {
		return "", newCredentialError(phaseFlush, reasonOSError, err)
	}
	if existing != nil {
		now, err := readSecureFile(s.ops, s.pol, s.targetFD, s.name, credentialMaxEnv)
		if err != nil {
			return "", err
		}
		if now.Snap != existing.Snap || !bytes.Equal(now.Data, existing.Data) {
			return "", newCredentialError(phaseVerify, reasonSnapshotChanged, nil)
		}
		if err := s.ops.Renameat(st.dirFD, "env", s.targetFD, s.name); err != nil {
			return "", newCredentialError(phasePublish, reasonOSError, err)
		}
		st.haveFile = false
		s.published, s.publication = true, publishedRename
	} else {
		if err := s.ops.Linkat(st.dirFD, "env", s.targetFD, s.name, 0); err != nil {
			reason := reasonOSError
			if errors.Is(err, unix.EEXIST) {
				reason = reasonUnexpectedExisting
			}
			return "", newCredentialError(phasePublish, reason, err)
		}
		s.published, s.publication = true, publishedLink
		if err := s.ops.Unlinkat(st.dirFD, "env", 0); err != nil {
			s.cleanup = append(s.cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
		}
		st.haveFile = false
	}
	live, err := readSecureFile(s.ops, s.pol, s.targetFD, s.name, credentialMaxEnv)
	if err != nil {
		return "", err
	}
	if live.Snap.ID != snap.ID || !bytes.Equal(live.Data, content) {
		return "", newCredentialError(phaseVerify, reasonByteContentMismatch, nil)
	}
	if err := s.ops.Fsync(s.targetFD); err != nil {
		return "", newCredentialError(phaseFlush, reasonOSError, err)
	}
	return s.publication, nil
}

// cleanStage removes only what this invocation created: the staged file if it
// is still there and still the same inode, then the stage directory.
func (s *credentialSession) cleanStage(st *credentialStage) {
	if st.haveFile {
		unlinkOwned(s.ops, st.dirFD, "env", st.fileID, &s.cleanup)
	}
	if !st.haveDir {
		return
	}
	if st.dirFD > 0 {
		if err := s.ops.Close(st.dirFD); err != nil {
			s.cleanup = append(s.cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
		}
	}
	var named unix.Stat_t
	if err := unix.Fstatat(s.targetFD, st.name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		s.cleanup = append(s.cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
		return
	}
	if (fileID{Dev: uint64(named.Dev), Ino: uint64(named.Ino)}) != st.dirID {
		s.cleanup = append(s.cleanup, cleanupRecord(phaseCleanup, reasonStageChanged, nil))
		return
	}
	if err := s.ops.Unlinkat(s.targetFD, st.name, unix.AT_REMOVEDIR); err != nil {
		s.cleanup = append(s.cleanup, cleanupRecord(phaseCleanup, reasonOSError, err))
	}
}
