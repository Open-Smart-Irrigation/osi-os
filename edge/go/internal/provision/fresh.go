package provision

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/chirpstack/chirpstack/api/go/v4/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"osi-edge/internal/jsvalue"
)

// Private fresh reconciliation (PLAN row 3): make a blank ChirpStack hold the
// OSI tenant, three applications, ten device profiles and the gateway, and
// record the thirteen resulting ids in UCI. Everything is injected: the four
// generated clients, the eight codec files as bytes and two UCI callbacks.
// Nothing here opens a file, starts a process, dials, reads the environment
// or is called by the command line.
//
// Trust limits. The request is a caller's claim. Its generation and hold
// fields are checked for structural agreement only; its EUI fields are checked
// against each other, not against the device. None of it proves where the
// installation came from, that an installer lock is held, that identityd is
// quiet or that the UCI callbacks are atomic on the host. The caller owns all
// of that. Real ChirpStack 4.20.2 behaviour of profile Update and gateway
// Create stays unproven (C3); the tests use fakes.
//
// There is no whole-system transaction. A failure after some resources exist
// leaves them in place, and the next invocation reads first and repeats
// without a second create.

var (
	errFreshInvalid = errors.New("fresh: invalid request")
	errFreshRefused = errors.New("fresh: refused")
	errFreshHeld    = errors.New("fresh: held, reconciliation incomplete")
)

// freshUCI is the whole UCI surface: read the thirteen keys, and apply all
// thirteen in one transaction.
type freshUCI struct {
	Read       func(ctx context.Context, keys []string) (map[string]string, error)
	ApplyBatch func(ctx context.Context, values map[string]string) error
}

type freshRequest struct {
	Mode               Mode
	SelectedGeneration string
	HeldGeneration     string
	HoldActive         bool
	LocalEndpoint      string

	GatewayEUI       string // resolved canonical EUI
	DurableEUI       string // the persisted identity it must equal
	EUIAuthoritative bool
	RestartPending   bool

	TenantName string // optional, default "Open Smart Irrigation"
	Region     string // optional, default "EU868", else a common.Region name

	Codecs       freshCodecAssets
	Tenants      api.TenantServiceClient
	Applications api.ApplicationServiceClient
	Profiles     api.DeviceProfileServiceClient
	Gateways     api.GatewayServiceClient
	UCI          freshUCI
}

type freshResult struct {
	Expected    ExpectedImportIdentity
	GatewayEUI  string
	UCIMappings map[string]string
}

type freshRun struct {
	req        freshRequest
	tenantName string
	region     common.Region
	scripts    map[freshCodecID]string
}

func freshInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errFreshInvalid}, args...)...)
}

func newFreshRun(req freshRequest) (*freshRun, error) {
	if req.Mode != ModeFresh {
		return nil, ErrUnsupportedMode
	}
	if req.SelectedGeneration == "" || req.HeldGeneration != req.SelectedGeneration || !req.HoldActive {
		return nil, fmt.Errorf("%w: generation or hold", ErrInvalidHold)
	}
	if !validateLoopbackEndpoint(req.LocalEndpoint) {
		return nil, freshInvalid("endpoint")
	}
	if !freshCanonicalEUI(req.GatewayEUI) || req.GatewayEUI != req.DurableEUI || req.GatewayEUI == freshSentinelEUI ||
		!req.EUIAuthoritative || req.RestartPending {
		return nil, freshInvalid("gateway identity")
	}
	if req.Tenants == nil || req.Applications == nil || req.Profiles == nil || req.Gateways == nil ||
		req.UCI.Read == nil || req.UCI.ApplyBatch == nil {
		return nil, freshInvalid("nil client or callback")
	}
	run := &freshRun{req: req, tenantName: req.TenantName}
	if run.tenantName == "" {
		run.tenantName = freshDefaultTenantName
	}
	if jsvalue.Trim(run.tenantName) != run.tenantName || len(run.tenantName) > 200 || strings.ContainsRune(run.tenantName, 0) {
		return nil, freshInvalid("tenant name")
	}
	regionName := req.Region
	if regionName == "" {
		regionName = "EU868"
	}
	value, ok := common.Region_value[regionName]
	if !ok {
		return nil, freshInvalid("region")
	}
	run.region = common.Region(value)
	scripts, err := validateFreshCodecs(req.Codecs)
	if err != nil {
		return nil, err
	}
	run.scripts = scripts
	return run, nil
}

// reconcileFresh runs the whole reconciliation: tenant, applications,
// profiles, gateway, then UCI.
func reconcileFresh(ctx context.Context, req freshRequest) (freshResult, error) {
	run, err := newFreshRun(req)
	if err != nil {
		return freshResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return freshResult{}, fmt.Errorf("fresh: %w", err)
	}
	tenantID, err := run.tenant(ctx)
	if err != nil {
		return freshResult{}, err
	}
	appIDs, err := run.applications(ctx, tenantID)
	if err != nil {
		return freshResult{}, err
	}
	profileIDs, err := run.profiles(ctx, tenantID)
	if err != nil {
		return freshResult{}, err
	}
	if err := freshDistinct(appIDs[:], "application"); err != nil {
		return freshResult{}, err
	}
	if err := freshDistinct(profileIDs[:], "device profile"); err != nil {
		return freshResult{}, err
	}
	if err := run.gateway(ctx, tenantID); err != nil {
		return freshResult{}, err
	}
	mappings := make(map[string]string, len(freshUCIKeys))
	for i, id := range appIDs {
		mappings[freshUCIKeys[i]] = id
	}
	for i, id := range profileIDs {
		mappings[freshUCIKeys[len(appIDs)+i]] = id
	}
	if err := run.uci(ctx, mappings); err != nil {
		return freshResult{}, err
	}
	result := freshResult{
		Expected: ExpectedImportIdentity{
			TenantID: tenantID,
			Applications: ExpectedApplicationSlots{
				Sensors: appIDs[0], Actuators: appIDs[1], FieldTester: appIDs[2],
			},
			Profiles: ExpectedProfileSlots{
				KIWI: profileIDs[0], STREGA: profileIDs[1], STREGAGen2: profileIDs[2], LSN50: profileIDs[3], CLOVER: profileIDs[4],
				RAK10701: profileIDs[5], S2120: profileIDs[6], LORAIN: profileIDs[7], UC512: profileIDs[8], SDI12: profileIDs[9],
			},
		},
		GatewayEUI:  req.GatewayEUI,
		UCIMappings: make(map[string]string, len(mappings)),
	}
	for k, v := range mappings {
		result.UCIMappings[k] = v
	}
	return result, nil
}

func freshDistinct(ids []string, what string) error {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		key := jsvalue.Lower(id)
		if seen[key] {
			return fmt.Errorf("%w: two %s slots resolve to one id", errFreshRefused, what)
		}
		seen[key] = true
	}
	return nil
}

// stopped reports a cancelled context before a reconciliation step.
func stopped(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("fresh: %w", err)
	}
	return nil
}

// afterFailedCreate decides what a failed create allows: a refusal or a dead
// context stops at once; a lost reply or an existing resource allows exactly
// one read to find out whether the resource is there.
func afterFailedCreate(ctx context.Context, what string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("fresh: %w", cerr)
	}
	if classifyFreshRPC(err) == outcomeDefinitive {
		return fmt.Errorf("fresh: create %s: %w", what, err)
	}
	return nil
}

func (r *freshRun) tenant(ctx context.Context) (string, error) {
	items, err := freshListTenants(ctx, r.req.Tenants)
	if err != nil {
		return "", err
	}
	id, found, err := r.pickTenant(items, true)
	if err != nil {
		return "", err
	}
	if found {
		return id, nil
	}
	created, err := r.req.Tenants.Create(ctx, &api.CreateTenantRequest{Tenant: &api.Tenant{
		Name: r.tenantName, Description: freshTenantDescription, CanHaveGateways: true,
	}})
	if err == nil {
		return r.tenantReadback(ctx, created.GetId())
	}
	if err := afterFailedCreate(ctx, "tenant", err); err != nil {
		return "", err
	}
	// A lost reply: one more look, by exact name only. The sole-default
	// fallback is not available here.
	items, lerr := freshListTenants(ctx, r.req.Tenants)
	if lerr != nil {
		return "", fmt.Errorf("%w: tenant create reply lost and the follow-up list failed: %w", errFreshHeld, lerr)
	}
	id, found, perr := r.pickTenant(items, false)
	if perr != nil {
		return "", perr
	}
	if !found {
		return "", fmt.Errorf("%w: tenant create reply lost and no tenant of that name exists", errFreshHeld)
	}
	return r.tenantReadback(ctx, id)
}

// pickTenant chooses from a complete listing. An exact name wins and must be
// able to have gateways. Otherwise, only when allowDefault is set, a listing
// of exactly one eligible tenant is the default. Several unmatched tenants
// are never narrowed down.
func (r *freshRun) pickTenant(items []*api.TenantListItem, allowDefault bool) (string, bool, error) {
	var named *api.TenantListItem
	for _, item := range items {
		if item.GetName() == r.tenantName {
			if named != nil {
				return "", false, fmt.Errorf("%w: two tenants have the configured name", errFreshRefused)
			}
			named = item
		}
	}
	if named != nil {
		if !named.GetCanHaveGateways() {
			return "", false, fmt.Errorf("%w: the named tenant cannot have gateways", errFreshRefused)
		}
		return named.GetId(), true, nil
	}
	if !allowDefault || len(items) == 0 {
		return "", false, nil
	}
	if len(items) != 1 || !items[0].GetCanHaveGateways() {
		return "", false, fmt.Errorf("%w: no tenant has the configured name and there is no single eligible default", errFreshRefused)
	}
	return items[0].GetId(), true, nil
}

func (r *freshRun) tenantReadback(ctx context.Context, id string) (string, error) {
	if !freshUUID(id) {
		return "", fmt.Errorf("%w: tenant id is not a UUID", errFreshRefused)
	}
	resp, err := r.req.Tenants.Get(ctx, &api.GetTenantRequest{Id: id})
	if err != nil {
		return "", fmt.Errorf("fresh: get tenant: %w", err)
	}
	t := resp.GetTenant()
	if jsvalue.Lower(t.GetId()) != jsvalue.Lower(id) || t.GetName() != r.tenantName || !t.GetCanHaveGateways() {
		return "", fmt.Errorf("%w: tenant readback differs", errFreshRefused)
	}
	return id, nil
}

func (r *freshRun) applications(ctx context.Context, tenantID string) ([3]string, error) {
	var ids [3]string
	if err := stopped(ctx); err != nil {
		return ids, err
	}
	items, err := freshListApplications(ctx, r.req.Applications, tenantID)
	if err != nil {
		return ids, err
	}
	for i, spec := range freshApps {
		if err := stopped(ctx); err != nil {
			return ids, err
		}
		id, count := pickApplication(items, spec.name)
		if count > 1 {
			return ids, fmt.Errorf("%w: two applications are named %q", errFreshRefused, spec.name)
		}
		if count == 0 {
			created, err := r.req.Applications.Create(ctx, &api.CreateApplicationRequest{Application: &api.Application{
				TenantId: tenantID, Name: spec.name, Description: spec.description,
			}})
			if err == nil {
				id = created.GetId()
			} else {
				if err := afterFailedCreate(ctx, spec.slot, err); err != nil {
					return ids, err
				}
				// A lost reply or an existing resource: one scoped re-list.
				relisted, lerr := freshListApplications(ctx, r.req.Applications, tenantID)
				if lerr != nil {
					return ids, fmt.Errorf("%w: application create unconfirmed: %w", errFreshHeld, lerr)
				}
				items = relisted
				if id, count = pickApplication(items, spec.name); count != 1 {
					return ids, fmt.Errorf("%w: application %s is not uniquely present after create", errFreshHeld, spec.slot)
				}
			}
			if !freshUUID(id) {
				return ids, fmt.Errorf("%w: application %s id is not a UUID", errFreshRefused, spec.slot)
			}
		}
		if err := r.applicationReadback(ctx, tenantID, id, spec); err != nil {
			return ids, err
		}
		ids[i] = id
	}
	return ids, nil
}

func pickApplication(items []*api.ApplicationListItem, name string) (string, int) {
	id, count := "", 0
	for _, item := range items {
		if item.GetName() == name {
			id, count = item.GetId(), count+1
		}
	}
	return id, count
}

func (r *freshRun) applicationReadback(ctx context.Context, tenantID, id string, spec freshAppSpec) error {
	resp, err := r.req.Applications.Get(ctx, &api.GetApplicationRequest{Id: id})
	if err != nil {
		return fmt.Errorf("fresh: get application %s: %w", spec.slot, err)
	}
	a := resp.GetApplication()
	if jsvalue.Lower(a.GetId()) != jsvalue.Lower(id) || a.GetTenantId() != tenantID || a.GetName() != spec.name {
		return fmt.Errorf("%w: application %s readback differs", errFreshRefused, spec.slot)
	}
	return nil
}

func (r *freshRun) profiles(ctx context.Context, tenantID string) ([10]string, error) {
	var ids [10]string
	if err := stopped(ctx); err != nil {
		return ids, err
	}
	items, err := freshListProfiles(ctx, r.req.Profiles, tenantID)
	if err != nil {
		return ids, err
	}
	for i, spec := range freshProfiles {
		if err := stopped(ctx); err != nil {
			return ids, err
		}
		id, count := pickProfile(items, spec.name)
		if count > 1 {
			return ids, fmt.Errorf("%w: two device profiles are named %q", errFreshRefused, spec.name)
		}
		if count == 0 {
			created, err := r.req.Profiles.Create(ctx, &api.CreateDeviceProfileRequest{DeviceProfile: r.newProfile(tenantID, spec)})
			if err == nil {
				id = created.GetId()
			} else {
				if err := afterFailedCreate(ctx, spec.slot, err); err != nil {
					return ids, err
				}
				relisted, lerr := freshListProfiles(ctx, r.req.Profiles, tenantID)
				if lerr != nil {
					return ids, fmt.Errorf("%w: profile create unconfirmed: %w", errFreshHeld, lerr)
				}
				items = relisted
				if id, count = pickProfile(items, spec.name); count != 1 {
					return ids, fmt.Errorf("%w: profile %s is not uniquely present after create", errFreshHeld, spec.slot)
				}
			}
			if !freshUUID(id) {
				return ids, fmt.Errorf("%w: profile %s id is not a UUID", errFreshRefused, spec.slot)
			}
		}
		if err := r.ensureProfile(ctx, tenantID, id, spec); err != nil {
			return ids, err
		}
		ids[i] = id
	}
	return ids, nil
}

func pickProfile(items []*api.DeviceProfileListItem, name string) (string, int) {
	id, count := "", 0
	for _, item := range items {
		if item.GetName() == name {
			id, count = item.GetId(), count+1
		}
	}
	return id, count
}

// newProfile is the helper's buildDeviceProfileMessage for a new profile.
func (r *freshRun) newProfile(tenantID string, spec freshProfileSpec) *api.DeviceProfile {
	p := &api.DeviceProfile{
		TenantId:                tenantID,
		Name:                    spec.name,
		Description:             spec.description,
		Region:                  r.region,
		MacVersion:              common.MacVersion_LORAWAN_1_0_3,
		RegParamsRevision:       common.RegParamsRevision_RP002_1_0_3,
		AdrAlgorithmId:          "default",
		SupportsOtaa:            true,
		FlushQueueOnActivate:    true,
		UplinkInterval:          3600,
		DeviceStatusReqInterval: 1,
	}
	if spec.codec != codecNone {
		p.AutoDetectMeasurements = true
		p.PayloadCodecRuntime = api.CodecRuntime_JS
		p.PayloadCodecScript = r.scripts[spec.codec]
	}
	return p
}

func (r *freshRun) getProfile(ctx context.Context, tenantID, id string, spec freshProfileSpec) (*api.DeviceProfile, error) {
	resp, err := r.req.Profiles.Get(ctx, &api.GetDeviceProfileRequest{Id: id})
	if err != nil {
		return nil, fmt.Errorf("fresh: get device profile %s: %w", spec.slot, err)
	}
	p := resp.GetDeviceProfile()
	if p == nil || jsvalue.Lower(p.GetId()) != jsvalue.Lower(id) || p.GetTenantId() != tenantID || p.GetName() != spec.name {
		return nil, fmt.Errorf("%w: device profile %s readback differs", errFreshRefused, spec.slot)
	}
	return p, nil
}

// ensureProfile reads one profile in full and repairs only its codec fields.
// An existing nonempty JS codec on KIWI or CLOVER stays, the RAK profile has
// no codec, and a profile that already agrees causes no Update.
func (r *freshRun) ensureProfile(ctx context.Context, tenantID, id string, spec freshProfileSpec) error {
	got, err := r.getProfile(ctx, tenantID, id, spec)
	if err != nil {
		return err
	}
	if spec.codec == codecNone {
		return nil
	}
	hasJS := got.GetPayloadCodecRuntime() == api.CodecRuntime_JS && freshNormalizeText(got.GetPayloadCodecScript()) != ""
	desired := r.scripts[spec.codec]
	switch {
	case spec.keepExisting && hasJS:
		return nil
	case hasJS && freshNormalizeText(got.GetPayloadCodecScript()) == desired && got.GetAutoDetectMeasurements():
		return nil
	}
	expected := proto.Clone(got).(*api.DeviceProfile)
	expected.PayloadCodecRuntime = api.CodecRuntime_JS
	expected.PayloadCodecScript = desired
	expected.AutoDetectMeasurements = true
	_, uerr := r.req.Profiles.Update(ctx, &api.UpdateDeviceProfileRequest{DeviceProfile: proto.Clone(expected).(*api.DeviceProfile)})
	if uerr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("fresh: %w", cerr)
		}
		if classifyFreshRPC(uerr) != outcomeAmbiguous {
			return fmt.Errorf("fresh: update device profile %s: %w", spec.slot, uerr)
		}
	}
	after, gerr := r.getProfile(ctx, tenantID, id, spec)
	if gerr != nil {
		return fmt.Errorf("%w: profile %s update unconfirmed: %w", errFreshHeld, spec.slot, gerr)
	}
	if !freshProfileMatches(after, expected) {
		return fmt.Errorf("%w: profile %s differs from the intended update", errFreshHeld, spec.slot)
	}
	return nil
}

// freshProfileMatches compares known and unknown fields, with the script
// compared in its normalized form.
func freshProfileMatches(a, b *api.DeviceProfile) bool {
	ca, cb := proto.Clone(a).(*api.DeviceProfile), proto.Clone(b).(*api.DeviceProfile)
	ca.PayloadCodecScript = freshNormalizeText(ca.PayloadCodecScript)
	cb.PayloadCodecScript = freshNormalizeText(cb.PayloadCodecScript)
	return proto.Equal(ca, cb)
}

func (r *freshRun) gateway(ctx context.Context, tenantID string) error {
	if err := stopped(ctx); err != nil {
		return err
	}
	eui := r.req.GatewayEUI
	resp, err := r.req.Gateways.Get(ctx, &api.GetGatewayRequest{GatewayId: eui})
	if err == nil {
		return r.gatewayCheck(resp.GetGateway(), tenantID)
	}
	if status.Code(err) != codes.NotFound {
		return fmt.Errorf("fresh: get gateway: %w", err)
	}
	if err := stopped(ctx); err != nil {
		return err
	}
	_, err = r.req.Gateways.Create(ctx, &api.CreateGatewayRequest{Gateway: &api.Gateway{
		GatewayId: eui, Name: eui, TenantId: tenantID, StatsInterval: 30,
	}})
	if err != nil {
		if err := afterFailedCreate(ctx, "gateway", err); err != nil {
			return err
		}
	}
	resp, err = r.req.Gateways.Get(ctx, &api.GetGatewayRequest{GatewayId: eui})
	if err != nil {
		return fmt.Errorf("%w: gateway create unconfirmed: %w", errFreshHeld, err)
	}
	return r.gatewayCheck(resp.GetGateway(), tenantID)
}

func (r *freshRun) gatewayCheck(g *api.Gateway, tenantID string) error {
	if !freshEUIMatches(g.GetGatewayId(), r.req.GatewayEUI) {
		return fmt.Errorf("%w: gateway readback has another id", errFreshRefused)
	}
	if g.GetTenantId() != tenantID {
		return fmt.Errorf("%w: the gateway belongs to another tenant", errFreshRefused)
	}
	return nil
}

// uci writes the thirteen ids in one batch unless they are already there, then
// reads all thirteen back and accepts only exact agreement.
func (r *freshRun) uci(ctx context.Context, mappings map[string]string) error {
	if err := stopped(ctx); err != nil {
		return err
	}
	keys := append([]string(nil), freshUCIKeys[:]...)
	agrees := func(got map[string]string) bool {
		if len(got) != len(mappings) {
			return false
		}
		for k, v := range mappings {
			if got[k] != v {
				return false
			}
		}
		return true
	}
	current, err := r.req.UCI.Read(ctx, keys)
	if err != nil {
		return fmt.Errorf("%w: UCI read failed before any write: %w", errFreshHeld, err)
	}
	if agrees(current) {
		return nil
	}
	values := make(map[string]string, len(mappings))
	for k, v := range mappings {
		values[k] = v
	}
	applyErr := r.req.UCI.ApplyBatch(ctx, values)
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("fresh: %w", cerr)
	}
	after, rerr := r.req.UCI.Read(ctx, keys)
	if rerr != nil || !agrees(after) {
		if applyErr != nil {
			return fmt.Errorf("%w: UCI apply failed and the keys do not agree: %w", errFreshHeld, applyErr)
		}
		return fmt.Errorf("%w: UCI readback differs from what was applied", errFreshHeld)
	}
	return nil
}
