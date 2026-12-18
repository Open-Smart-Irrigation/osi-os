//go:build linux

package provision

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/chirpstack/chirpstack/api/go/v4/common"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

// Provisioning orchestration (PLAN row 4): the two synchronous pre-start
// entries, RunFresh and RunImportKeyOnly, wired from the accepted private
// modules. Everything is injected in the request: the CLI runner, the client
// binder, UCI callbacks, evidence callbacks and the codec bytes. The module
// reads no environment, opens no connection and starts no process of its own.
//
// One credential session, which holds the generation work directory's lock,
// stays open from the first check to the last and is released on every exit.
// That lock is cooperative serialisation, not proof of an outer installer
// lock and not protection against another destination generation.
//
// There is no whole-system transaction. Resources, UCI and the published
// environment file may survive a later failure; the durable candidate and the
// sanitized issuance and publication state say what is where. A success keeps
// the hold: nothing here releases it, writes a done marker or admits runtime.
//
// A client binder must authenticate the candidate token against the exact
// endpoint and return clients that use it; a client's presence alone is not
// authentication. The import interfaces below are the full generated service
// interfaces, so they still carry mutation methods. The import path calls
// only Get through the accepted verifier; tests observe that.

type (
	CredentialCLI    = credentialCLI
	FreshCodecAssets = freshCodecAssets
	FreshUCI         = freshUCI
)

// FreshClients are the four generated service clients a fresh run needs.
// Close, if set, is called once on every exit.
type FreshClients struct {
	Tenants      api.TenantServiceClient
	Applications api.ApplicationServiceClient
	Profiles     api.DeviceProfileServiceClient
	Gateways     api.GatewayServiceClient
	Close        func() error
}

// ImportClients are the two clients an import needs and nothing else.
type ImportClients struct {
	Apps     api.ApplicationServiceClient
	Profiles api.DeviceProfileServiceClient
	Close    func() error
}

type FreshClientBinder func(ctx context.Context, endpoint, token string) (FreshClients, error)

type ImportClientBinder func(ctx context.Context, endpoint, token string) (ImportClients, error)

type FreshRequest struct {
	Mode               Mode
	SelectedGeneration string
	HeldGeneration     string
	HoldActive         bool
	LocalEndpoint      string
	TargetPath         string
	WorkDir            string
	InheritedEnv       map[string]string

	GatewayEUI       string
	DurableEUI       string
	EUIAuthoritative bool
	RestartPending   bool
	TenantName       string
	Region           string

	Codecs FreshCodecAssets
	UCI    FreshUCI
	RunCLI CredentialCLI
	Bind   FreshClientBinder
	policy *fsPolicy
	ops    *fsOps
}

// ImportRequest carries the copied-card import. The expected identity comes
// from the caller; it is never read from the destination being checked.
// PreEvidence and PostEvidence are required boundaries for the caller's own
// card checks; they are not evidence that such checks exist.
type ImportRequest struct {
	Preflight     ImportPreflightRequest
	LocalEndpoint string
	TargetPath    string
	WorkDir       string
	InheritedEnv  map[string]string

	RunCLI       CredentialCLI
	Bind         ImportClientBinder
	PreEvidence  func(ctx context.Context) error
	PostEvidence func(ctx context.Context) error
	policy       *fsPolicy
	ops          *fsOps
}

// Result is the fixed outcome of a run. It carries no token, path or id.
type Result struct {
	Mode        Mode
	Issuance    string
	Published   bool
	Publication string
	HoldKept    bool
}

// OrchestrationError is the only error these entries return. Its fields are
// fixed words, a small OS-code allowlist and counters; it has no cause and no
// Unwrap, and it matches ErrUnsupportedMode and ErrInvalidHold through Is.
type OrchestrationError struct {
	Phase        string
	Reason       string
	OSCode       string
	ExitCode     int
	Issuance     string
	Published    bool
	Publication  string
	CleanupCount int
	LinkCount    int
	HoldKept     bool

	kind error
}

func (e *OrchestrationError) Error() string {
	return "provision: phase=" + e.Phase + " reason=" + e.Reason + " os=" + e.OSCode +
		" exit=" + strconv.Itoa(e.ExitCode) + " issuance=" + e.Issuance +
		" published=" + strconv.FormatBool(e.Published) + " publication=" + e.Publication +
		" cleanup=" + strconv.Itoa(e.CleanupCount) + " links=" + strconv.Itoa(e.LinkCount) + " hold=kept"
}

func (e *OrchestrationError) Is(target error) bool { return e.kind != nil && target == e.kind }

const (
	orchPhaseValidate  = "validate"
	orchPhaseSession   = "session"
	orchPhaseEvidence  = "evidence"
	orchPhaseCorrelate = "correlate"
	orchPhaseCandidate = "candidate"
	orchPhaseReconcile = "reconcile"
	orchPhasePreflight = "preflight"
	orchPhasePublish   = "publish"
	orchPhasePostCheck = "post_check"
	orchPhaseClose     = "close"

	orchReasonInvalid        = "invalid_request"
	orchReasonNilSeam        = "nil_seam"
	orchReasonIdentity       = "identity_invalid"
	orchReasonCodec          = "codec_invalid"
	orchReasonVariant        = "unsupported_variant"
	orchReasonCorrelation    = "correlation_mismatch"
	orchReasonUnrelated      = "target_unrelated"
	orchReasonEvidence       = "evidence_failed"
	orchReasonHeld           = "held"
	orchReasonRefused        = "refused"
	orchReasonMismatch       = "identity_mismatch"
	orchReasonRPC            = "rpc_failed"
	orchReasonCanceled       = "canceled"
	orchReasonCloseFailed    = "close_failed"
	orchReasonPostCheck      = "post_check_failed"
	orchReasonFailed         = "failed"
	orchReasonBindFailed     = "bind_failed"
	orchReasonSessionRefused = "session_refused"
)

// orchRun is the state of one entry call.
type orchRun struct {
	mode    Mode
	s       *credentialSession
	closers []func() error
	extra   int // close failures that happened outside the session
}

// orchErr is private to internal phase checks. Exported outcome errors from
// injected callbacks are untrusted and must be classified like any raw error.
type orchErr struct {
	phase, reason string
	kind          error
}

func (e *orchErr) Error() string        { return "provision: " + e.reason }
func (e *orchErr) Is(target error) bool { return e.kind != nil && target == e.kind }

func newOrchError(phase, reason string, kind error) *orchErr {
	return &orchErr{phase: phase, reason: reason, kind: kind}
}

func orchOutcome(phase, reason string, kind error) *OrchestrationError {
	return &OrchestrationError{Phase: phase, Reason: reason, Issuance: issuanceNone, HoldKept: true, kind: kind}
}

// wrap turns any failure into an OrchestrationError carrying the session's
// current state. Raw causes are classified into fixed words and dropped.
func (r *orchRun) wrap(phase string, err error) *OrchestrationError {
	var out *OrchestrationError
	var local *orchErr
	var ce *credentialError
	switch {
	case errors.As(err, &local):
		out = orchOutcome(local.phase, local.reason, local.kind)
	case errors.As(err, &ce):
		out = orchOutcome(ce.Phase, ce.Reason, nil)
		out.OSCode, out.ExitCode, out.LinkCount = ce.OSCode, ce.ExitCode, ce.LinkCount
	default:
		out = orchOutcome(phase, orchClassify(err), nil)
		switch {
		case errors.Is(err, ErrUnsupportedMode):
			out.kind = ErrUnsupportedMode
		case errors.Is(err, ErrInvalidHold):
			out.kind = ErrInvalidHold
		}
	}
	if r.s != nil {
		out.Issuance, out.Published, out.Publication = r.s.issuance, r.s.published, r.s.publication
		out.CleanupCount = len(r.s.cleanup)
	}
	return out
}

// orchClassify names a non-credential failure with a fixed reason.
func orchClassify(err error) string {
	switch {
	case errors.Is(err, ErrUnsupportedMode):
		return reasonUnsupportedMode
	case errors.Is(err, ErrInvalidHold):
		return reasonHoldInvalid
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return orchReasonCanceled
	case errors.Is(err, errUnsupportedImportVariant):
		return orchReasonVariant
	case errors.Is(err, errFreshHeld):
		return orchReasonHeld
	case errors.Is(err, errFreshRefused):
		return orchReasonRefused
	case errors.Is(err, errFreshInvalid), errors.Is(err, errEmptyIdentifier):
		return orchReasonInvalid
	case errors.Is(err, errApplicationMismatch), errors.Is(err, errDeviceProfileMismatch):
		return orchReasonMismatch
	}
	if c := status.Code(err); c != codes.OK && c != codes.Unknown {
		return orchReasonRPC
	}
	return orchReasonFailed
}

func (r *orchRun) result() Result {
	res := Result{Mode: r.mode, Issuance: issuanceNone, HoldKept: true}
	if r.s != nil {
		res.Issuance, res.Published, res.Publication = r.s.issuance, r.s.published, r.s.publication
	}
	return res
}

// finish releases the bound clients and the session on every exit and merges
// any close failure into the outcome without losing published state.
func (r *orchRun) finish(phase string, primary error) (Result, error) {
	closeFailed := false
	for i := len(r.closers) - 1; i >= 0; i-- {
		if err := r.closers[i](); err != nil {
			r.extra++
			closeFailed = true
		}
	}
	var closeErr error
	if r.s != nil {
		if err := r.s.Close(); err != nil {
			closeErr, closeFailed = err, true
			r.extra++
		}
	}
	res := r.result()
	switch {
	case primary != nil:
		oe := r.wrap(phase, primary)
		oe.CleanupCount += r.extra
		return res, oe
	case closeFailed:
		oe := orchOutcome(orchPhaseClose, orchReasonCloseFailed, nil)
		if closeErr != nil {
			if ce := new(credentialError); errors.As(closeErr, &ce) {
				oe.OSCode = ce.OSCode
			}
		}
		oe.Issuance, oe.Published, oe.Publication = res.Issuance, res.Published, res.Publication
		oe.CleanupCount = r.extra
		return res, oe
	}
	return res, nil
}

func (r *orchRun) alive(ctx context.Context, phase string) error {
	if err := ctx.Err(); err != nil {
		return newOrchError(phase, orchReasonCanceled, nil)
	}
	return nil
}

func orchHold(sel, held string, active bool) error {
	if sel == "" || held != sel || !active {
		return newOrchError(orchPhaseValidate, reasonHoldInvalid, ErrInvalidHold)
	}
	return nil
}

func orchInherited(env map[string]string) error {
	for _, key := range credentialOwnedKeys {
		if env[key] != "" {
			return newOrchError(orchPhaseValidate, reasonInheritedConflict, nil)
		}
	}
	return nil
}

func importIdentityComplete(exp ExpectedImportIdentity) bool {
	a, p := exp.Applications, exp.Profiles
	for _, v := range []string{
		exp.TenantID, a.Sensors, a.Actuators, a.FieldTester,
		p.KIWI, p.STREGA, p.STREGAGen2, p.LSN50, p.CLOVER, p.RAK10701, p.S2120, p.LORAIN, p.UC512, p.SDI12,
	} {
		if v == "" {
			return false
		}
	}
	return true
}

// orchWant lists the fifteen owned values in file order.
func orchWant(endpoint, token string, exp ExpectedImportIdentity) [15]string {
	a, p := exp.Applications, exp.Profiles
	return [15]string{
		endpoint, token, a.Sensors, a.Actuators, a.FieldTester,
		p.KIWI, p.STREGA, p.STREGAGen2, p.LSN50, p.CLOVER, p.RAK10701, p.S2120, p.LORAIN, p.UC512, p.SDI12,
	}
}

// readEnv reads the target file as the credential module does and parses it.
func (r *orchRun) readEnv() (credentialEnv, error) {
	s := r.s
	res, err := readSecureFile(s.ops, s.pol, s.targetFD, s.name, credentialMaxEnv)
	if err != nil {
		return credentialEnv{}, err
	}
	env, reason := parseCredentialEnv(res.Data, s.cfg.InheritedEnv)
	if reason != "" {
		return credentialEnv{}, newCredentialError(phaseDecode, reason, nil)
	}
	return env, nil
}

// envAgrees compares the published or copied file's effective values with the
// expected ones. A nil token skips the key, for a copied file whose old key is
// never trusted.
func envAgrees(env credentialEnv, want [15]string, token *string) bool {
	for i, key := range credentialOwnedKeys {
		v, ok := env.owned[key]
		if !ok {
			return false
		}
		if i == 1 && token == nil {
			continue
		}
		if v.Value != want[i] {
			return false
		}
	}
	return true
}

// session opens the credential session around a captured authenticate-and-bind
// closure. The closure is the only authentication the run has.
func (r *orchRun) openSession(cfg credentialConfig) error {
	s, err := openCredentialSession(cfg)
	if err != nil {
		return err
	}
	r.s = s
	return nil
}

var errOrchBind = errors.New("provision: client binding failed")

// RunFresh provisions a blank installation: local checks, one pinned session,
// candidate key, reconciliation of the ChirpStack objects and UCI, credential
// publication, then a secure post-check of the file, UCI and the live objects.
func RunFresh(ctx context.Context, req FreshRequest) (Result, error) {
	r := &orchRun{mode: ModeFresh}
	phase := orchPhaseValidate
	err := r.runFresh(ctx, req, &phase)
	return r.finish(phase, err)
}

func (r *orchRun) runFresh(ctx context.Context, req FreshRequest, phase *string) error {
	tenantName, err := orchValidateFresh(req)
	if err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhaseValidate); err != nil {
		return err
	}
	var bound FreshClients
	have := false
	auth := func(ctx context.Context, endpoint, token string) error {
		c, err := req.Bind(ctx, endpoint, token)
		if c.Close != nil {
			r.closers = append(r.closers, c.Close)
		}
		if err != nil {
			return errOrchBind
		}
		if c.Tenants == nil || c.Applications == nil || c.Profiles == nil || c.Gateways == nil {
			return errOrchBind
		}
		bound, have = c, true
		return nil
	}
	*phase = orchPhaseSession
	if err := r.openSession(credentialConfig{
		Mode: ModeFresh, SelectedGeneration: req.SelectedGeneration, HeldGeneration: req.HeldGeneration, HoldActive: req.HoldActive,
		LocalEndpoint: req.LocalEndpoint, TargetPath: req.TargetPath, WorkDir: req.WorkDir,
		RunCLI: req.RunCLI, AuthCheck: auth, InheritedEnv: req.InheritedEnv, policy: req.policy, ops: req.ops,
	}); err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhaseCandidate); err != nil {
		return err
	}
	*phase = orchPhaseCandidate
	if err := r.s.prepareCandidate(ctx); err != nil {
		return err
	}
	if !have {
		return newOrchError(orchPhaseCandidate, orchReasonBindFailed, nil)
	}
	*phase = orchPhaseCorrelate
	if err := r.correlateFresh(); err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhaseReconcile); err != nil {
		return err
	}
	*phase = orchPhaseReconcile
	fres, err := reconcileFresh(ctx, freshRequest{
		Mode: ModeFresh, SelectedGeneration: req.SelectedGeneration, HeldGeneration: req.HeldGeneration, HoldActive: req.HoldActive,
		LocalEndpoint: req.LocalEndpoint, GatewayEUI: req.GatewayEUI, DurableEUI: req.DurableEUI,
		EUIAuthoritative: req.EUIAuthoritative, RestartPending: req.RestartPending,
		TenantName: tenantName, Region: req.Region, Codecs: req.Codecs,
		Tenants: bound.Tenants, Applications: bound.Applications, Profiles: bound.Profiles, Gateways: bound.Gateways, UCI: req.UCI,
	})
	if err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhasePublish); err != nil {
		return err
	}
	*phase = orchPhasePublish
	if _, err := r.s.publish(ctx, credentialPublishInput{Applications: fres.Expected.Applications, Profiles: fres.Expected.Profiles}); err != nil {
		return err
	}
	*phase = orchPhasePostCheck
	return r.postCheckFresh(ctx, req, bound, fres)
}

// orchValidateFresh runs every local check that needs no I/O and no client,
// so a bad request is refused before a key is minted.
func orchValidateFresh(req FreshRequest) (string, error) {
	if req.Mode != ModeFresh {
		return "", newOrchError(orchPhaseValidate, reasonUnsupportedMode, ErrUnsupportedMode)
	}
	if err := orchHold(req.SelectedGeneration, req.HeldGeneration, req.HoldActive); err != nil {
		return "", err
	}
	if !validateLoopbackEndpoint(req.LocalEndpoint) {
		return "", newOrchError(orchPhaseValidate, reasonEndpointInvalid, nil)
	}
	if req.RunCLI == nil || req.Bind == nil || req.UCI.Read == nil || req.UCI.ApplyBatch == nil {
		return "", newOrchError(orchPhaseValidate, orchReasonNilSeam, nil)
	}
	if !freshCanonicalEUI(req.GatewayEUI) || req.GatewayEUI != req.DurableEUI || req.GatewayEUI == freshSentinelEUI ||
		!req.EUIAuthoritative || req.RestartPending {
		return "", newOrchError(orchPhaseValidate, orchReasonIdentity, nil)
	}
	name := req.TenantName
	if name == "" {
		name = freshDefaultTenantName
	}
	if jsvalue.Trim(name) != name || len(name) > 200 || strings.ContainsRune(name, 0) {
		return "", newOrchError(orchPhaseValidate, orchReasonInvalid, nil)
	}
	region := req.Region
	if region == "" {
		region = "EU868"
	}
	if _, ok := common.Region_value[region]; !ok {
		return "", newOrchError(orchPhaseValidate, orchReasonInvalid, nil)
	}
	if _, err := validateFreshCodecs(req.Codecs); err != nil {
		return "", newOrchError(orchPhaseValidate, orchReasonCodec, nil)
	}
	if err := orchInherited(req.InheritedEnv); err != nil {
		return "", err
	}
	return name, nil
}

// correlateFresh lets a restart continue only over a file this generation
// wrote: a present target must carry the candidate key and the endpoint.
func (r *orchRun) correlateFresh() error {
	s := r.s
	var st unix.Stat_t
	err := unix.Fstatat(s.targetFD, s.name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return newCredentialError(phaseMetadata, reasonOSError, err)
	}
	env, err := r.readEnv()
	if err != nil {
		return err
	}
	key, okKey := env.owned[credentialKeyAPIKey]
	url, okURL := env.owned[credentialKeyAPIURL]
	if !okKey || !okURL || key.Value != s.token || url.Value != s.cfg.LocalEndpoint {
		return newOrchError(orchPhaseCorrelate, orchReasonUnrelated, nil)
	}
	return nil
}

func (r *orchRun) postCheckFresh(ctx context.Context, req FreshRequest, c FreshClients, fres freshResult) error {
	s := r.s
	if err := s.checkBackup(); err != nil {
		return err
	}
	env, err := r.readEnv()
	if err != nil {
		return err
	}
	token := s.token
	if !envAgrees(env, orchWant(req.LocalEndpoint, token, fres.Expected), &token) {
		return newOrchError(orchPhasePostCheck, orchReasonPostCheck, nil)
	}
	keys := append([]string(nil), freshUCIKeys[:]...)
	uci, err := req.UCI.Read(ctx, keys)
	if err != nil || len(uci) != len(fres.UCIMappings) {
		return newOrchError(orchPhasePostCheck, orchReasonPostCheck, nil)
	}
	for k, v := range fres.UCIMappings {
		if uci[k] != v {
			return newOrchError(orchPhasePostCheck, orchReasonPostCheck, nil)
		}
	}
	if err := verifyImportedExpectedIdentity(ctx, c.Applications, c.Profiles, fres.Expected); err != nil {
		return err
	}
	resp, err := c.Gateways.Get(ctx, &api.GetGatewayRequest{GatewayId: req.GatewayEUI})
	if err != nil {
		return err
	}
	if g := resp.GetGateway(); !freshEUIMatches(g.GetGatewayId(), req.GatewayEUI) || g.GetTenantId() != fres.Expected.TenantID {
		return newOrchError(orchPhasePostCheck, orchReasonMismatch, nil)
	}
	return nil
}

// RunImportKeyOnly gives a copied installation a new API key and nothing
// else. The copied key is never authenticated: local structure and the
// caller's pre-evidence come first, then the candidate key, then a Get-only
// check of the expected objects through clients bound to that candidate, then
// the key-only publication, a post-check and the caller's post-evidence.
func RunImportKeyOnly(ctx context.Context, req ImportRequest) (Result, error) {
	r := &orchRun{mode: ModeImportKeyOnly}
	phase := orchPhaseValidate
	err := r.runImport(ctx, req, &phase)
	return r.finish(phase, err)
}

func (r *orchRun) runImport(ctx context.Context, req ImportRequest, phase *string) error {
	pre := req.Preflight
	if pre.Mode != ModeImportKeyOnly {
		return newOrchError(orchPhaseValidate, reasonUnsupportedMode, ErrUnsupportedMode)
	}
	if err := orchHold(pre.SelectedGeneration, pre.HeldGeneration, pre.HoldActive); err != nil {
		return err
	}
	if !validateLoopbackEndpoint(req.LocalEndpoint) {
		return newOrchError(orchPhaseValidate, reasonEndpointInvalid, nil)
	}
	if len(pre.Expected.Absent) > 0 {
		return newOrchError(orchPhaseValidate, orchReasonVariant, errUnsupportedImportVariant)
	}
	if !importIdentityComplete(pre.Expected) {
		return newOrchError(orchPhaseValidate, orchReasonIdentity, nil)
	}
	if req.RunCLI == nil || req.Bind == nil || req.PreEvidence == nil || req.PostEvidence == nil {
		return newOrchError(orchPhaseValidate, orchReasonNilSeam, nil)
	}
	if err := orchInherited(req.InheritedEnv); err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhaseValidate); err != nil {
		return err
	}
	var bound ImportClients
	have := false
	auth := func(ctx context.Context, endpoint, token string) error {
		c, err := req.Bind(ctx, endpoint, token)
		if c.Close != nil {
			r.closers = append(r.closers, c.Close)
		}
		if err != nil {
			return errOrchBind
		}
		if c.Apps == nil || c.Profiles == nil {
			return errOrchBind
		}
		bound, have = c, true
		return nil
	}
	*phase = orchPhaseSession
	if err := r.openSession(credentialConfig{
		Mode: ModeImportKeyOnly, SelectedGeneration: pre.SelectedGeneration, HeldGeneration: pre.HeldGeneration, HoldActive: pre.HoldActive,
		LocalEndpoint: req.LocalEndpoint, TargetPath: req.TargetPath, WorkDir: req.WorkDir,
		RunCLI: req.RunCLI, AuthCheck: auth, InheritedEnv: req.InheritedEnv, policy: req.policy, ops: req.ops,
	}); err != nil {
		return err
	}
	*phase = orchPhaseCorrelate
	if err := r.correlateImport(req); err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhaseEvidence); err != nil {
		return err
	}
	*phase = orchPhaseEvidence
	if err := req.PreEvidence(ctx); err != nil {
		return newOrchError(orchPhaseEvidence, orchReasonEvidence, nil)
	}
	if err := r.alive(ctx, orchPhaseCandidate); err != nil {
		return err
	}
	*phase = orchPhaseCandidate
	if err := r.s.prepareCandidate(ctx); err != nil {
		return err
	}
	if !have {
		return newOrchError(orchPhaseCandidate, orchReasonBindFailed, nil)
	}
	if err := r.alive(ctx, orchPhasePreflight); err != nil {
		return err
	}
	*phase = orchPhasePreflight
	if err := RunImportPreflight(ctx, bound.Apps, bound.Profiles, pre); err != nil {
		return err
	}
	if err := r.alive(ctx, orchPhasePublish); err != nil {
		return err
	}
	*phase = orchPhasePublish
	if _, err := r.s.publish(ctx, credentialPublishInput{}); err != nil {
		return err
	}
	*phase = orchPhasePostCheck
	if err := r.s.checkBackup(); err != nil {
		return err
	}
	env, err := r.readEnv()
	if err != nil {
		return err
	}
	token := r.s.token
	if !envAgrees(env, orchWant(req.LocalEndpoint, token, pre.Expected), &token) {
		return newOrchError(orchPhasePostCheck, orchReasonPostCheck, nil)
	}
	if err := r.alive(ctx, orchPhaseEvidence); err != nil {
		return err
	}
	*phase = orchPhaseEvidence
	if err := req.PostEvidence(ctx); err != nil {
		return newOrchError(orchPhaseEvidence, orchReasonEvidence, nil)
	}
	return nil
}

// correlateImport checks the copied file before any key is minted: a safe
// backup and target, an unambiguous parse, and the supplied endpoint and
// thirteen ids in the file. The copied key itself is never looked at.
func (r *orchRun) correlateImport(req ImportRequest) error {
	if err := r.s.checkBackup(); err != nil {
		return err
	}
	env, err := r.readEnv()
	if err != nil {
		return err
	}
	if !envAgrees(env, orchWant(req.LocalEndpoint, "", req.Preflight.Expected), nil) {
		return newOrchError(orchPhaseCorrelate, orchReasonCorrelation, nil)
	}
	return nil
}
