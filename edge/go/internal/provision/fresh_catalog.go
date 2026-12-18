package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

// The fixed catalog a fresh install gets, taken from scripts/chirpstack-bootstrap.js
// (names, descriptions, slot order) and the osi-chirpstack-helper profile
// defaults. Only the tenant name and the region can be chosen by a caller.

const (
	freshPageSize          = 100
	freshMaxPages          = 50
	freshDefaultTenantName = "Open Smart Irrigation"
	freshTenantDescription = "OSI bootstrap tenant"
	freshSentinelEUI       = "0101010101010101"
	freshUCIPrefix         = "osi-server.cloud."
)

type freshAppSpec struct {
	slot, name, description string
}

var freshApps = [...]freshAppSpec{
	{"Sensors", "OSI Sensors", "KIWI soil sensors and Dragino LSN50 dendrometers"},
	{"Actuators", "OSI Actuators", "STREGA smart irrigation valves"},
	{"FieldTester", "OSI Field Tester", "RAK10701 field coverage testing"},
}

type freshCodecID int

const (
	codecNone freshCodecID = iota
	codecStregaGen1
	codecStregaGen2
	codecLSN50
	codecS2120
	codecLoRain
	codecUC512
	codecSDI12
	codecTektelic
)

type freshProfileSpec struct {
	slot, name, description string
	codec                   freshCodecID
	keepExisting            bool // an existing nonempty JS codec stays as it is
}

// Same order as importProfileSlots.
var freshProfiles = [...]freshProfileSpec{
	{"KIWI", "OSI KIWI Sensor", "Kiwi soil moisture & temperature (LoRaWAN 1.0.3 OTAA)", codecTektelic, true},
	{"STREGA", "OSI STREGA Valve", "Strega smart irrigation valve (LoRaWAN 1.0.3 OTAA)", codecStregaGen1, false},
	{"STREGA_GEN2", "OSI STREGA Valve Gen2", "Strega SV2 smart irrigation valve, Gen2 scheduler (LoRaWAN 1.0.3 OTAA)", codecStregaGen2, false},
	{"LSN50", "OSI Dragino LSN50", "Dragino LSN50 temperature & dendrometer ADC (LoRaWAN 1.0.3 OTAA)", codecLSN50, false},
	{"CLOVER", "OSI CLOVER Sensor", "TEKTELIC CLOVER agriculture sensor (LoRaWAN 1.0.3 OTAA)", codecTektelic, true},
	{"RAK10701", "OSI RAK Field Tester", "RAK10701 LoRaWAN coverage field tester", codecNone, false},
	{"S2120", "OSI SenseCAP S2120", "SenseCAP S2120 8-in-1 weather station (LoRaWAN 1.0.3 OTAA)", codecS2120, false},
	{"LORAIN", "OSI Aqua-Scope LoRain", "Aqua-Scope LoRain RANLWE01 rain gauge (LoRaWAN 1.0.3 OTAA)", codecLoRain, false},
	{"UC512", "OSI Milesight UC512", "Milesight UC512 dual-valve controller (LoRaWAN 1.0.3 OTAA)", codecUC512, false},
	{"SDI12", "OSI SDI-12 Soil Node", "Dragino SDI-12-LB/LS soil probe converter (LoRaWAN 1.0.3 OTAA)", codecSDI12, false},
}

// The thirteen UCI keys, in slot order: three applications then ten profiles.
var freshUCIKeys = [...]string{
	freshUCIPrefix + "chirpstack_app_sensors",
	freshUCIPrefix + "chirpstack_app_actuators",
	freshUCIPrefix + "chirpstack_app_field_tester",
	freshUCIPrefix + "chirpstack_profile_kiwi",
	freshUCIPrefix + "chirpstack_profile_strega",
	freshUCIPrefix + "chirpstack_profile_strega_gen2",
	freshUCIPrefix + "chirpstack_profile_lsn50",
	freshUCIPrefix + "chirpstack_profile_clover",
	freshUCIPrefix + "chirpstack_profile_rak10701",
	freshUCIPrefix + "chirpstack_profile_s2120",
	freshUCIPrefix + "chirpstack_profile_lorain",
	freshUCIPrefix + "chirpstack_profile_uc512",
	freshUCIPrefix + "chirpstack_profile_sdi12",
}

// freshCodecAssets carries the eight shipped decoder files as raw bytes. The
// module does no file I/O; the caller reads them and this checks them.
type freshCodecAssets struct {
	StregaGen1, StregaGen2, LSN50, S2120, LoRain, UC512, SDI12, Tektelic []byte
}

func (a freshCodecAssets) bytes(id freshCodecID) []byte {
	switch id {
	case codecStregaGen1:
		return a.StregaGen1
	case codecStregaGen2:
		return a.StregaGen2
	case codecLSN50:
		return a.LSN50
	case codecS2120:
		return a.S2120
	case codecLoRain:
		return a.LoRain
	case codecUC512:
		return a.UC512
	case codecSDI12:
		return a.SDI12
	case codecTektelic:
		return a.Tektelic
	}
	return nil
}

// Pinned digests of the shipped files: the raw bytes, and the bytes as the
// bootstrap sends them (CRLF to LF, JavaScript outer trim).
var freshCodecPins = map[freshCodecID][2]string{
	codecStregaGen1: {"1b17af7dc596dea5525ac359fa344627a130ad7f4d222488f0a5af57df9c3276", "5eea708c9b11d860a6c15b3446bdb7ac70ca2f11c06637d1d8b95528e42d475d"},
	codecStregaGen2: {"7b8c41793627ddb618fb24a361b6235dd701fd603fae6dc111dbbfe529f09ee6", "2a64fbc6888ff4a09c9c6290421540598c5dd03a74b97e91d7a5f7dfed9fb199"},
	codecLSN50:      {"8293ec0f5053a7dc69b22bd7984446061383bda43805a55c2335e491ecbdb6b9", "db43231b91b6a3aac24b1bb04e7f9002fd7cead721c377dfec2fb9752c50e1e1"},
	codecS2120:      {"63c70a54a33e945a19e22f10837a7dbd5705de095888b4cce2ef1b08867676a6", "63c70a54a33e945a19e22f10837a7dbd5705de095888b4cce2ef1b08867676a6"},
	codecLoRain:     {"cfcf63981486c868be43c499265993dbcb56b6337eba615cc5589bf6bae57c94", "9ff2a6ccfa3afe77fe89243b9fa0b958b7c54aaeabc1bb55b691a649a77dc347"},
	codecUC512:      {"8bba6b22786b3d264e9057871f8425a6035f768d244ad654dbab2711a46476b3", "8434675a699896d34b4bd51ba966cd67de1df1be7d073a8202c00fa928420237"},
	codecSDI12:      {"487f7e85cc35a8debff89174204eab415e93dedd2524a9bf32374ac7f18ac254", "fac8e5fc34c5e7e8be47b38c71ebd0174cc3a81891f58bb1615500948c816cc3"},
	codecTektelic:   {"7a431498c3370082b1f4a76d1f2536250827bb65a044196d96160db4c259d97c", "b16c464b3031c7196c1debf7c5d148294e733aac22e593765b92959393cf7a3f"},
}

// freshNormalizeText is the bootstrap's normalizeCodecScript.
func freshNormalizeText(s string) string {
	return jsvalue.Trim(strings.ReplaceAll(s, "\r\n", "\n"))
}

func freshSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// validateFreshCodecs checks all eight assets before any RPC and returns the
// normalized script for each.
func validateFreshCodecs(assets freshCodecAssets) (map[freshCodecID]string, error) {
	scripts := make(map[freshCodecID]string, len(freshCodecPins))
	for id := codecStregaGen1; id <= codecTektelic; id++ {
		raw := assets.bytes(id)
		if len(raw) == 0 || !utf8.Valid(raw) {
			return nil, fmt.Errorf("%w: codec %d is empty or not UTF-8", errFreshInvalid, id)
		}
		wire := freshNormalizeText(string(raw))
		pin := freshCodecPins[id]
		if freshSum(raw) != pin[0] || freshSum([]byte(wire)) != pin[1] || wire == "" {
			return nil, fmt.Errorf("%w: codec %d does not match its pinned digest", errFreshInvalid, id)
		}
		scripts[id] = wire
	}
	return scripts, nil
}

func freshHex(s string, upper bool) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'A' && c <= 'F':
		case c >= 'a' && c <= 'f':
			if upper {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// freshCanonicalEUI is sixteen upper-case hexadecimal digits.
func freshCanonicalEUI(s string) bool { return len(s) == 16 && freshHex(s, true) }

// freshEUIMatches compares a returned gateway id, which ChirpStack may return
// in lower case, with the canonical EUI.
func freshEUIMatches(got, want string) bool {
	return len(got) == 16 && freshHex(got, false) && jsvalue.Lower(got) == jsvalue.Lower(want)
}

// freshUUID is the canonical 36-character hyphenated form.
func freshUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
			continue
		}
		if !freshHex(s[i:i+1], false) {
			return false
		}
	}
	return true
}

type freshOutcome int

const (
	outcomeDefinitive freshOutcome = iota // the request was refused; nothing was committed
	outcomeAmbiguous                      // the reply was lost; the change may have committed
	outcomeExists                         // the resource is already there
)

func classifyFreshRPC(err error) freshOutcome {
	switch status.Code(err) {
	case codes.AlreadyExists:
		return outcomeExists
	case codes.Unavailable, codes.Unknown, codes.Internal, codes.DeadlineExceeded, codes.Aborted, codes.DataLoss:
		return outcomeAmbiguous
	}
	return outcomeDefinitive
}

// freshPager validates one listing across its pages: a page of at most one
// hundred rows, every id a canonical UUID and new, progress on every page, a
// total that the pages add up to, and a finite page count.
type freshPager struct {
	offset uint32
	pages  int
	seen   map[string]bool
}

func newFreshPager() *freshPager { return &freshPager{seen: make(map[string]bool)} }

func (p *freshPager) accept(total uint32, ids []string) (bool, error) {
	p.pages++
	if p.pages > freshMaxPages || len(ids) > freshPageSize {
		return false, fmt.Errorf("%w: listing is too large", errFreshRefused)
	}
	for _, id := range ids {
		key := jsvalue.Lower(id)
		if !freshUUID(id) || p.seen[key] {
			return false, fmt.Errorf("%w: listing has an invalid or repeated id", errFreshRefused)
		}
		p.seen[key] = true
	}
	p.offset += uint32(len(ids))
	switch {
	case p.offset > total:
		return false, fmt.Errorf("%w: listing exceeds its total count", errFreshRefused)
	case p.offset == total:
		return true, nil
	case len(ids) < freshPageSize:
		return false, fmt.Errorf("%w: listing is truncated", errFreshRefused)
	}
	return false, nil
}

func freshListTenants(ctx context.Context, c api.TenantServiceClient) ([]*api.TenantListItem, error) {
	var items []*api.TenantListItem
	pager := newFreshPager()
	for {
		resp, err := c.List(ctx, &api.ListTenantsRequest{Limit: freshPageSize, Offset: pager.offset})
		if err != nil {
			return nil, fmt.Errorf("fresh: list tenants: %w", err)
		}
		ids := make([]string, 0, len(resp.GetResult()))
		for _, item := range resp.GetResult() {
			ids = append(ids, item.GetId())
		}
		done, err := pager.accept(resp.GetTotalCount(), ids)
		if err != nil {
			return nil, err
		}
		items = append(items, resp.GetResult()...)
		if done {
			return items, nil
		}
	}
}

func freshListApplications(ctx context.Context, c api.ApplicationServiceClient, tenantID string) ([]*api.ApplicationListItem, error) {
	var items []*api.ApplicationListItem
	pager := newFreshPager()
	for {
		resp, err := c.List(ctx, &api.ListApplicationsRequest{Limit: freshPageSize, Offset: pager.offset, TenantId: tenantID})
		if err != nil {
			return nil, fmt.Errorf("fresh: list applications: %w", err)
		}
		ids := make([]string, 0, len(resp.GetResult()))
		for _, item := range resp.GetResult() {
			ids = append(ids, item.GetId())
		}
		done, err := pager.accept(resp.GetTotalCount(), ids)
		if err != nil {
			return nil, err
		}
		items = append(items, resp.GetResult()...)
		if done {
			return items, nil
		}
	}
}

func freshListProfiles(ctx context.Context, c api.DeviceProfileServiceClient, tenantID string) ([]*api.DeviceProfileListItem, error) {
	var items []*api.DeviceProfileListItem
	pager := newFreshPager()
	for {
		resp, err := c.List(ctx, &api.ListDeviceProfilesRequest{Limit: freshPageSize, Offset: pager.offset, TenantId: tenantID, TenantOnly: true})
		if err != nil {
			return nil, fmt.Errorf("fresh: list device profiles: %w", err)
		}
		ids := make([]string, 0, len(resp.GetResult()))
		for _, item := range resp.GetResult() {
			ids = append(ids, item.GetId())
		}
		done, err := pager.accept(resp.GetTotalCount(), ids)
		if err != nil {
			return nil, err
		}
		items = append(items, resp.GetResult()...)
		if done {
			return items, nil
		}
	}
}
