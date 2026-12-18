package main

// osi-sdi12-commissioning recipe deployment: saveSentekLayout,
// applyDesiredRecipe, rollbackCompatibleRecipe, pollDeployments and
// observeAcquisition. Every ChirpStack call goes to the local network server;
// nothing here contacts the cloud.

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const sdi12CommissioningWindow = 12 * time.Hour

var (
	sdi12BoundedCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	sdi12VWCChannel  = regexp.MustCompile(`^vwc_\d+$`)
	sdi12VICChannel  = regexp.MustCompile(`^soil_vic_\d+$`)
)

func init() {
	registerTimer("sdi12-recipe-poll-inject", time.Minute, 15*time.Second, (*backend).sdi12RecipePoll)
}

// sdi12Problem is commissioningError (and the Tensiomark module's fail).
type sdi12Problem struct {
	status int
	code   string
}

func (e *sdi12Problem) Error() string { return "sdi12_commissioning_error" }

func sdi12Fail(status int, code string) error { return &sdi12Problem{status, code} }

// sdi12ProblemOf is the status and code a handler reads from a thrown error:
// a database or other failure has no status and no lower-case code.
func sdi12ProblemOf(err error) (int, string) {
	var problem *sdi12Problem
	if errors.As(err, &problem) {
		return problem.status, problem.code
	}
	return 0, ""
}

// sdi12ChirpStackFailure is chirpStackFailure. The helper's errors carry a
// numeric gRPC code or an enqueue_* classification, neither of which names a
// gRPC status, so 0.9 stores every one as chirpstack_unknown.
var sdi12ChirpStackFailure = sdi12Fail(502, "chirpstack_unknown")

func sdi12ISO(t time.Time) string { return jsdate.ISOString(t) }

// sdi12Arg binds a value read through rowsToValues back into SQL.
func sdi12Arg(value jsvalue.Value) any {
	switch value.Kind {
	case jsvalue.Number:
		if value.Num == math.Trunc(value.Num) && math.Abs(value.Num) <= 1<<53 {
			return int64(value.Num)
		}
		return value.Num
	case jsvalue.String:
		return value.MustString()
	}
	return nil
}

func sdi12Changed(result interface{ RowsAffected() (int64, error) }, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func sdi12Row(ctx context.Context, tx *farmConn, query string, args ...any) (jsvalue.Value, bool, error) {
	rows, err := rainRows(ctx, tx, query, args...)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, false, err
	}
	return rows[0], true, nil
}

func sdi12Active(status jsvalue.Value) bool {
	return sdi12Is(status, "queueing") || sdi12Is(status, "queued")
}

// sdi12SaveSentekLayout is saveSentekLayout for a layout the route already
// validated; it answers the canonical layout and depths.
func (b *backend) sdi12SaveSentekLayout(ctx context.Context, eui string, input jsvalue.Value) (sdi12Canonical, error) {
	canonical, ok := sdi12Canonicalize(input)
	if !ok {
		return canonical, sdi12Fail(400, "invalid_layout")
	}
	now := sdi12ISO(eventTraceNow())
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		device, found, err := sdi12Row(ctx, tx, "SELECT type_id FROM devices WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !found {
			return sdi12Fail(404, "device_not_found")
		}
		if !sdi12Is(device.Get("type_id"), "DRAGINO_SDI12") {
			return sdi12Fail(409, "wrong_device_type")
		}
		deployment, exists, err := sdi12Row(ctx, tx, "SELECT status FROM sdi12_recipe_deployments WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if exists && sdi12Active(deployment.Get("status")) {
			return sdi12Fail(409, "deployment_in_progress")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_profile = ?, sdi12_probe_status = ?, "+
			"sdi12_channel_layout_json = ?, soil_moisture_probe_depths_json = ?, "+
			"soil_moisture_probe_depths_configured = ?, sdi12_value_count = ?, "+
			"sync_version = COALESCE(sync_version, ?) + ?, updated_at = ? WHERE deveui = ?",
			"SENTEK_ENVIROSCAN", "manual", sdi12JSON(canonical.layout), sdi12JSON(canonical.depths), 1, nil, 0, 1, now, eui); err != nil {
			return err
		}
		recipe := sdi12JSON(canonical.recipe)
		if exists {
			changed, err := sdi12Changed(tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET desired_version = desired_version + ?, "+
				"desired_layout_hash = ?, desired_recipe_json = ?, status = ?, "+
				"queue_item_ids_json = ?, queued_at = ?, queue_drained_at = ?, "+
				"commissioning_deadline_at = ?, observed_count = ?, failed_observation_count = ?, "+
				"last_observed_at = ?, last_error_code = ?, updated_at = ? "+
				"WHERE deveui = ? AND status NOT IN (?, ?)",
				1, canonical.hash, recipe, "not_applied", nil, nil, nil, nil, 0, 0, nil, nil, now, eui, "queueing", "queued"))
			if err != nil {
				return err
			}
			if changed != 1 {
				return sdi12Fail(409, "deployment_in_progress")
			}
		} else if _, err := tx.ExecContext(ctx, "INSERT INTO sdi12_recipe_deployments ("+
			"deveui, desired_version, desired_layout_hash, desired_recipe_json, status, "+
			"queue_item_ids_json, queued_at, queue_drained_at, commissioning_deadline_at, "+
			"observed_count, failed_observation_count, last_observed_at, last_error_code, "+
			"compatible_recipe_json, compatible_layout_json, compatible_at, updated_at"+
			") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			eui, 1, canonical.hash, recipe, "not_applied", nil, nil, nil, nil, 0, 0, nil, nil, nil, nil, nil, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sdi12_identify_attempts WHERE deveui = ?", eui)
		return err
	})
	return canonical, err
}

// sdi12DeployClaim is the claim of an apply or a rollback.
type sdi12DeployClaim struct {
	recipe  jsvalue.Value
	version any           // desired_version as the claim wrote it
	before  jsvalue.Value // the deployment row before the claim
	// Rollback only.
	layoutJSON, depthsJSON string
}

func (c *sdi12DeployClaim) frames() [][]byte {
	var out [][]byte
	for _, frame := range c.recipe.Get("frames").List {
		data, _ := base64.StdEncoding.DecodeString(frame.Get("base64").MustString())
		out = append(out, data)
	}
	return out
}

func (b *backend) sdi12ClaimDesired(ctx context.Context, eui, now, deadline string) (*sdi12DeployClaim, error) {
	var claim *sdi12DeployClaim
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		device, found, err := sdi12Row(ctx, tx,
			"SELECT type_id, sdi12_probe_profile, sdi12_channel_layout_json FROM devices WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !found {
			return sdi12Fail(404, "device_not_found")
		}
		if !sdi12Is(device.Get("type_id"), "DRAGINO_SDI12") {
			return sdi12Fail(409, "wrong_device_type")
		}
		if !sdi12Is(device.Get("sdi12_probe_profile"), "SENTEK_ENVIROSCAN") {
			return sdi12Fail(409, "wrong_probe_profile")
		}
		canonical, ok := sdi12Canonicalize(sdi12StoredJSON(device.Get("sdi12_channel_layout_json")))
		if !ok {
			return sdi12Fail(400, "invalid_layout")
		}
		deployment, exists, err := sdi12Row(ctx, tx, "SELECT * FROM sdi12_recipe_deployments WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !exists || !deployment.Get("desired_recipe_json").Truthy() {
			return sdi12Fail(409, "desired_recipe_missing")
		}
		if sdi12Active(deployment.Get("status")) {
			return sdi12Fail(409, "deployment_in_progress")
		}
		if !sdi12Is(deployment.Get("desired_layout_hash"), canonical.hash) ||
			!sdi12DeepEqual(sdi12StoredJSON(deployment.Get("desired_recipe_json")), canonical.recipe) {
			return sdi12Fail(409, "desired_recipe_mismatch")
		}
		version := sdi12Arg(deployment.Get("desired_version"))
		changed, err := sdi12Changed(tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, commissioning_deadline_at = ?, "+
			"updated_at = ? WHERE deveui = ? AND desired_version = ? AND status NOT IN (?, ?)",
			"queueing", deadline, now, eui, version, "queueing", "queued"))
		if err != nil {
			return err
		}
		if changed != 1 {
			return sdi12Fail(409, "deployment_in_progress")
		}
		claim = &sdi12DeployClaim{recipe: canonical.recipe, version: version, before: deployment}
		return nil
	})
	return claim, err
}

func (b *backend) sdi12ClaimedUpdate(ctx context.Context, query string, args ...any) error {
	return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		changed, err := sdi12Changed(tx.ExecContext(ctx, query, args...))
		if err == nil && changed != 1 {
			err = sdi12Fail(409, "deployment_claim_lost")
		}
		return err
	})
}

func (b *backend) sdi12RestoreSnapshot(ctx context.Context, eui string, claim *sdi12DeployClaim) error {
	row := claim.before
	column := func(name string) any { return sdi12Arg(row.Get(name)) }
	return b.sdi12ClaimedUpdate(ctx, "UPDATE sdi12_recipe_deployments SET desired_version = ?, desired_layout_hash = ?, "+
		"desired_recipe_json = ?, status = ?, queue_item_ids_json = ?, queued_at = ?, "+
		"queue_drained_at = ?, commissioning_deadline_at = ?, observed_count = ?, "+
		"failed_observation_count = ?, last_observed_at = ?, last_error_code = ?, "+
		"compatible_recipe_json = ?, compatible_layout_json = ?, compatible_at = ?, updated_at = ? "+
		"WHERE deveui = ? AND desired_version = ? AND status = ?",
		column("desired_version"), column("desired_layout_hash"), column("desired_recipe_json"), column("status"),
		column("queue_item_ids_json"), column("queued_at"), column("queue_drained_at"),
		column("commissioning_deadline_at"), column("observed_count"), column("failed_observation_count"),
		column("last_observed_at"), column("last_error_code"), column("compatible_recipe_json"),
		column("compatible_layout_json"), column("compatible_at"), column("updated_at"), eui,
		claim.version, "queueing")
}

func (b *backend) sdi12PrepareEnqueue(ctx context.Context, eui string, claim *sdi12DeployClaim, now, deadline string) error {
	return b.sdi12ClaimedUpdate(ctx, "UPDATE sdi12_recipe_deployments SET queue_item_ids_json = ?, queued_at = ?, "+
		"queue_drained_at = ?, commissioning_deadline_at = ?, observed_count = ?, "+
		"failed_observation_count = ?, last_observed_at = ?, last_error_code = ?, updated_at = ? "+
		"WHERE deveui = ? AND desired_version = ? AND status = ?",
		nil, nil, nil, deadline, 0, 0, nil, nil, now, eui, claim.version, "queueing")
}

// sdi12SettleFailure is settleApplyFailure: frames already queued leave the
// deployment degraded with a fresh deadline, none leave it not applied.
func (b *backend) sdi12SettleFailure(ctx context.Context, eui string, claim *sdi12DeployClaim, ids []string, now time.Time, code string) error {
	stamp := sdi12ISO(now)
	status, idsJSON, queuedAt, deadline := "not_applied", any(nil), any(nil), any(nil)
	if len(ids) > 0 {
		status, idsJSON, queuedAt, deadline = "degraded", sdi12IDsJSON(ids), stamp, sdi12ISO(now.Add(sdi12CommissioningWindow))
	}
	return b.sdi12ClaimedUpdate(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, queue_item_ids_json = ?, "+
		"queued_at = ?, queue_drained_at = ?, commissioning_deadline_at = ?, "+
		"observed_count = ?, failed_observation_count = ?, last_observed_at = ?, "+
		"last_error_code = ?, updated_at = ? "+
		"WHERE deveui = ? AND desired_version = ? AND status = ?",
		status, idsJSON, queuedAt, nil, deadline, 0, 0, nil, code, stamp, eui, claim.version, "queueing")
}

func sdi12IDsJSON(ids []string) string {
	values := make([]jsvalue.Value, len(ids))
	for i, id := range ids {
		values[i] = jsvalue.Str(id)
	}
	return sdi12JSON(jsvalue.Arr(values...))
}

// sdi12QueueEmpty is the preflight read of the device queue.
func sdi12QueueEmpty(ctx context.Context, radio *valveRadio, eui string) (bool, error) {
	items, err := radio.readValveQueue(ctx, eui)
	return len(items) == 0, err
}

// sdi12EnqueueRecipe queues every frame as a confirmed FPort 2 downlink and
// returns the accepted queue ids, also those before a failure.
func sdi12EnqueueRecipe(ctx context.Context, radio *valveRadio, eui string, claim *sdi12DeployClaim) ([]string, error) {
	var ids []string
	for _, frame := range claim.frames() {
		callCtx, stop := radio.request(ctx)
		reply, err := radio.Enqueue(callCtx, &api.EnqueueDeviceQueueItemRequest{
			QueueItem: &api.DeviceQueueItem{DevEui: eui, FPort: 2, Confirmed: true, Data: frame},
		})
		stop()
		// Any trimmed nonempty id is accepted, as in the 0.9 helper; the
		// valve paths' UUID check does not apply here.
		id := jsvalue.Trim(reply.GetId())
		if err != nil || id == "" {
			return ids, sdi12ChirpStackFailure
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// sdi12Projection reads a deployment with the column names sdi12Deployment
// projects.
const sdi12ProjectionSQL = `SELECT status AS sdi12_deployment_status,
  desired_version AS sdi12_deployment_desired_version,
  desired_layout_hash AS sdi12_deployment_desired_layout_hash,
  queued_at AS sdi12_deployment_queued_at,
  queue_drained_at AS sdi12_deployment_queue_drained_at,
  commissioning_deadline_at AS sdi12_deployment_commissioning_deadline_at,
  last_observed_at AS sdi12_deployment_last_observed_at,
  compatible_at AS sdi12_deployment_compatible_at,
  updated_at AS sdi12_deployment_updated_at,
  desired_recipe_json AS sdi12_deployment_desired_recipe_json,
  compatible_recipe_json AS sdi12_deployment_compatible_recipe_json,
  compatible_layout_json AS sdi12_deployment_compatible_layout_json,
  last_error_code AS sdi12_deployment_last_error_code
FROM sdi12_recipe_deployments WHERE deveui = ?`

func (b *backend) sdi12Projection(ctx context.Context, eui string) (jsvalue.Value, error) {
	rows, err := queryValues(ctx, b.db, sdi12ProjectionSQL, eui)
	if err != nil || len(rows) == 0 {
		return jsvalue.Nil(), err
	}
	return sdi12Deployment(rows[0]), nil
}

// sdi12ApplyDesired is applyDesiredRecipe.
func (b *backend) sdi12ApplyDesired(ctx context.Context, radio *valveRadio, eui string, at time.Time) (jsvalue.Value, error) {
	now, deadline := sdi12ISO(at), sdi12ISO(at.Add(sdi12CommissioningWindow))
	claim, err := b.sdi12ClaimDesired(ctx, eui, now, deadline)
	if err != nil {
		return jsvalue.Value{}, err
	}
	// settleApplyPreflightFailure: a degraded deployment keeps its state.
	preflight := func(code string) error {
		if sdi12Is(claim.before.Get("status"), "degraded") {
			return b.sdi12RestoreSnapshot(ctx, eui, claim)
		}
		return b.sdi12SettleFailure(ctx, eui, claim, nil, at, code)
	}
	empty, err := sdi12QueueEmpty(ctx, radio, eui)
	if err != nil {
		return jsvalue.Value{}, sdi12Either(preflight("chirpstack_unknown"), sdi12ChirpStackFailure)
	}
	if !empty {
		return jsvalue.Value{}, sdi12Either(preflight("device_queue_not_empty"), sdi12Fail(409, "device_queue_not_empty"))
	}
	if err := b.sdi12PrepareEnqueue(ctx, eui, claim, now, deadline); err != nil {
		return jsvalue.Value{}, err
	}
	ids, err := sdi12EnqueueRecipe(ctx, radio, eui, claim)
	if err != nil {
		return jsvalue.Value{}, sdi12Either(b.sdi12SettleFailure(ctx, eui, claim, ids, at, "chirpstack_unknown"), err)
	}
	if err := b.sdi12ClaimedUpdate(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, queue_item_ids_json = ?, "+
		"queued_at = ?, queue_drained_at = ?, commissioning_deadline_at = ?, "+
		"last_error_code = ?, updated_at = ? WHERE deveui = ? AND desired_version = ? AND status = ?",
		"queued", sdi12IDsJSON(ids), now, nil, deadline, nil, now, eui, claim.version, "queueing"); err != nil {
		return jsvalue.Value{}, err
	}
	return b.sdi12Projection(ctx, eui)
}

func (b *backend) sdi12ClaimRollback(ctx context.Context, eui, now, deadline string) (*sdi12DeployClaim, error) {
	var claim *sdi12DeployClaim
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		device, found, err := sdi12Row(ctx, tx, "SELECT type_id FROM devices WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !found {
			return sdi12Fail(404, "device_not_found")
		}
		if !sdi12Is(device.Get("type_id"), "DRAGINO_SDI12") {
			return sdi12Fail(409, "wrong_device_type")
		}
		deployment, exists, err := sdi12Row(ctx, tx, "SELECT * FROM sdi12_recipe_deployments WHERE deveui = ?", eui)
		if err != nil {
			return err
		}
		if !exists || !deployment.Get("compatible_recipe_json").Truthy() || !deployment.Get("compatible_layout_json").Truthy() {
			return sdi12Fail(409, "compatible_recipe_unavailable")
		}
		if sdi12Active(deployment.Get("status")) {
			return sdi12Fail(409, "deployment_in_progress")
		}
		compatible, ok := sdi12Canonicalize(sdi12StoredJSON(deployment.Get("compatible_layout_json")))
		if !ok || !sdi12DeepEqual(sdi12StoredJSON(deployment.Get("compatible_recipe_json")), compatible.recipe) {
			return sdi12Fail(409, "compatible_pair_mismatch")
		}
		current := deployment.Get("desired_version")
		next := current.OrEmpty().MustNumber() // Number(desired_version); null is 0
		retrying := sdi12Is(deployment.Get("status"), "degraded") &&
			sdi12Is(deployment.Get("desired_layout_hash"), compatible.hash) &&
			sdi12DeepEqual(sdi12StoredJSON(deployment.Get("desired_recipe_json")), compatible.recipe)
		if !retrying {
			next++
		}
		version := sdi12Arg(jsvalue.Num(next))
		changed, err := sdi12Changed(tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET desired_version = ?, desired_layout_hash = ?, "+
			"desired_recipe_json = ?, status = ?, commissioning_deadline_at = ?, updated_at = ? "+
			"WHERE deveui = ? AND desired_version = ? AND status NOT IN (?, ?)",
			version, compatible.hash, sdi12JSON(compatible.recipe), "queueing", deadline, now,
			eui, sdi12Arg(current), "queueing", "queued"))
		if err != nil {
			return err
		}
		if changed != 1 {
			return sdi12Fail(409, "deployment_in_progress")
		}
		claim = &sdi12DeployClaim{recipe: compatible.recipe, version: version, before: deployment,
			layoutJSON: sdi12JSON(compatible.layout), depthsJSON: sdi12JSON(compatible.depths)}
		return nil
	})
	return claim, err
}

// sdi12RollbackCompatible is rollbackCompatibleRecipe. A failure before any
// frame is queued restores the previous deployment.
func (b *backend) sdi12RollbackCompatible(ctx context.Context, radio *valveRadio, eui string, at time.Time) (jsvalue.Value, error) {
	now, deadline := sdi12ISO(at), sdi12ISO(at.Add(sdi12CommissioningWindow))
	claim, err := b.sdi12ClaimRollback(ctx, eui, now, deadline)
	if err != nil {
		return jsvalue.Value{}, err
	}
	empty, err := sdi12QueueEmpty(ctx, radio, eui)
	if err != nil {
		return jsvalue.Value{}, sdi12Either(b.sdi12RestoreSnapshot(ctx, eui, claim), sdi12ChirpStackFailure)
	}
	if !empty {
		return jsvalue.Value{}, sdi12Either(b.sdi12RestoreSnapshot(ctx, eui, claim), sdi12Fail(409, "device_queue_not_empty"))
	}
	if err := b.sdi12PrepareEnqueue(ctx, eui, claim, now, deadline); err != nil {
		return jsvalue.Value{}, err
	}
	ids, err := sdi12EnqueueRecipe(ctx, radio, eui, claim)
	if err != nil {
		if len(ids) == 0 {
			return jsvalue.Value{}, sdi12Either(b.sdi12RestoreSnapshot(ctx, eui, claim), err)
		}
		return jsvalue.Value{}, sdi12Either(b.sdi12SettleFailure(ctx, eui, claim, ids, at, "chirpstack_unknown"), err)
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		changed, err := sdi12Changed(tx.ExecContext(ctx, "UPDATE devices SET sdi12_probe_profile = ?, sdi12_probe_status = ?, "+
			"sdi12_value_count = ?, sdi12_channel_layout_json = ?, "+
			"soil_moisture_probe_depths_json = ?, soil_moisture_probe_depths_configured = ?, "+
			"sync_version = COALESCE(sync_version, ?) + ?, updated_at = ? WHERE deveui = ?",
			"SENTEK_ENVIROSCAN", "manual", nil, claim.layoutJSON, claim.depthsJSON, 1, 0, 1, now, eui))
		if err != nil {
			return err
		}
		if changed != 1 {
			return sdi12Fail(409, "device_not_found")
		}
		changed, err = sdi12Changed(tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, queue_item_ids_json = ?, "+
			"queued_at = ?, queue_drained_at = ?, commissioning_deadline_at = ?, "+
			"last_error_code = ?, updated_at = ? WHERE deveui = ? AND desired_version = ? AND status = ?",
			"queued", sdi12IDsJSON(ids), now, nil, deadline, nil, now, eui, claim.version, "queueing"))
		if err == nil && changed != 1 {
			err = sdi12Fail(409, "deployment_claim_lost")
		}
		return err
	})
	if err != nil {
		return jsvalue.Value{}, err
	}
	return b.sdi12Projection(ctx, eui)
}

// sdi12Either is the error a Node handler throws: a failing settlement
// replaces the failure it settles.
func sdi12Either(settle, failure error) error {
	if settle != nil {
		return settle
	}
	return failure
}

// Recipe poll state: flow context in Node-RED, gone on restart.
var (
	sdi12PollLastCount  = -1
	sdi12PollNoticedAt  time.Time
	sdi12PollNoticeGap  = 30 * time.Minute
	errSDI12PollSkipped = errors.New("no SDI-12 devices")
)

// sdi12PollHasDevices is recipePollHasDevices: no ChirpStack poll without an
// SDI-12 device (#252), logged on the transition and every 30 minutes.
func (b *backend) sdi12PollHasDevices(ctx context.Context) (bool, error) {
	var count int
	if err := b.db.QueryRowContext(ctx,
		"SELECT COUNT(*) AS n FROM devices WHERE type_id='DRAGINO_SDI12' AND deleted_at IS NULL").Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		now := eventTraceNow()
		if sdi12PollLastCount != 0 || now.Sub(sdi12PollNoticedAt) >= sdi12PollNoticeGap {
			log.Print("SDI12 recipe poll skipped: no DRAGINO_SDI12 devices on this gateway")
			sdi12PollNoticedAt = now
		}
	}
	sdi12PollLastCount = count
	return count != 0, nil
}

// sdi12RecipePoll is sdi12-recipe-poll-fn: every failure is a bounded warning.
func (b *backend) sdi12RecipePoll(ctx context.Context) error {
	err := b.sdi12PollDeployments(ctx)
	if err != nil && !errors.Is(err, errSDI12PollSkipped) {
		_, code := sdi12ProblemOf(err)
		if !sdi12BoundedCode.MatchString(code) {
			code = "unknown"
		}
		log.Printf("SDI12 recipe poll failed code=%s", code)
	}
	return nil
}

func (b *backend) sdi12PollDeployments(ctx context.Context) error {
	hasDevices, err := b.sdi12PollHasDevices(ctx)
	if err != nil {
		return err
	}
	if !hasDevices {
		return errSDI12PollSkipped
	}
	radio, err := openValveRadio()
	if err != nil {
		return err
	}
	defer radio.conn.Close()
	at := eventTraceNow()
	now := sdi12ISO(at)
	active, err := queryValues(ctx, b.db,
		"SELECT * FROM sdi12_recipe_deployments WHERE status IN (?, ?) AND queue_drained_at IS ?", "queueing", "queued", nil)
	if err != nil {
		return err
	}
	update := func(row jsvalue.Value, status string, drainedAt, code any) error {
		return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			_, err := tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, queue_drained_at = ?, "+
				"last_error_code = ?, updated_at = ? WHERE deveui = ? AND desired_version = ? "+
				"AND status = ? AND queue_drained_at IS ?",
				status, drainedAt, code, now, sdi12Arg(row.Get("deveui")), sdi12Arg(row.Get("desired_version")),
				sdi12Arg(row.Get("status")), nil)
			return err
		})
	}
	var pollFailure error
	for _, row := range active {
		ids := sdi12StoredIDs(row.Get("queue_item_ids_json"))
		if sdi12Is(row.Get("status"), "queueing") || len(ids) == 0 {
			if sdi12DeadlineReached(row, at) {
				if err := update(row, "degraded", nil, "queueing_interrupted"); err != nil {
					return err
				}
			}
			continue
		}
		items, err := radio.readValveQueue(ctx, row.Get("deveui").MustString())
		if err != nil {
			if pollFailure == nil {
				pollFailure = sdi12ChirpStackFailure
			}
			continue
		}
		remain := slices.ContainsFunc(items, func(item *api.DeviceQueueItem) bool {
			id := jsvalue.Trim(item.GetId())
			return id != "" && slices.Contains(ids, id)
		})
		switch {
		case !remain:
			err = update(row, "queued", now, nil)
		case sdi12DeadlineReached(row, at):
			err = update(row, "degraded", nil, "queue_delivery_timeout")
		}
		if err != nil {
			return err
		}
	}
	return pollFailure
}

// sdi12StoredIDs is storedQueueIds.
func sdi12StoredIDs(value jsvalue.Value) []string {
	parsed := sdi12StoredJSON(value)
	var ids []string
	for _, id := range parsed.List {
		if text := jsvalue.Trim(id.OrEmpty().MustString()); text != "" {
			ids = append(ids, text)
		}
	}
	return ids
}

// sdi12DeadlineReached is deadlineReached: an unparsable deadline never
// expires.
func sdi12DeadlineReached(row jsvalue.Value, now time.Time) bool {
	deadline, ok := jsdate.Parse(row.Get("commissioning_deadline_at").OrEmpty().MustString(), jsdate.ProcessZone())
	return ok && now.UnixMilli() >= deadline.UnixMilli()
}

// sdi12StrictlyAfter is strictlyAfter.
func sdi12StrictlyAfter(at time.Time, boundary jsvalue.Value) bool {
	limit, ok := jsdate.Parse(boundary.OrEmpty().MustString(), jsdate.ProcessZone())
	return ok && at.UnixMilli() > limit.UnixMilli()
}

// sdi12Observation is the input of observeAcquisition.
type sdi12Observation struct {
	eui, key   string
	observedAt string        // clampRecordedAt's ISO time
	profile    jsvalue.Value // row.sdi12_probe_profile
	layout     jsvalue.Value // row.sdi12_channel_layout_json
	reading    *sdi12Reading // nil for a rejected uplink
	// The write outcome holds only when the write inserted one row without
	// dead letters, quarantine or failure.
	clean bool
}

// sdi12ShouldObserve is shouldObserve over the config row.
func sdi12ShouldObserve(row jsvalue.Value) bool {
	status := row.Get("sdi12_deployment_status")
	return (sdi12Is(status, "queued") || sdi12Is(status, "observed_once")) &&
		row.Get("sdi12_deployment_queue_drained_at").Truthy()
}

// sdi12Matches is observationMatches.
func sdi12Matches(input sdi12Observation, device, deployment jsvalue.Value) bool {
	if !sdi12Is(input.profile, "SENTEK_ENVIROSCAN") || !sdi12Is(device.Get("sdi12_probe_profile"), "SENTEK_ENVIROSCAN") {
		return false
	}
	current, ok := sdi12Canonicalize(sdi12StoredJSON(device.Get("sdi12_channel_layout_json")))
	if !ok {
		return false
	}
	observed, ok := sdi12Canonicalize(input.layout)
	if !ok {
		return false
	}
	hash := deployment.Get("desired_layout_hash")
	if !sdi12Is(hash, current.hash) || !sdi12Is(hash, observed.hash) ||
		!sdi12DeepEqual(sdi12StoredJSON(deployment.Get("desired_recipe_json")), current.recipe) {
		return false
	}
	reading := input.reading
	if reading == nil || reading.noResponse || len(reading.unknown) > 0 || !input.clean {
		return false
	}
	var wantVWC, wantVIC []string
	for _, sensor := range current.layout.Get("sensors").List {
		channel := sensor.Get("channel").MustString()
		wantVWC = append(wantVWC, "vwc_"+channel)
		if sdi12Is(sensor.Get("type"), "TRISCAN") {
			wantVIC = append(wantVIC, "soil_vic_"+channel)
		}
	}
	return sdi12ExactChannels(reading.channels, sdi12VWCChannel, wantVWC) &&
		sdi12ExactChannels(reading.channels, sdi12VICChannel, wantVIC)
}

// sdi12ExactChannels is exactFiniteChannels.
func sdi12ExactChannels(channels []sdi12Channel, family *regexp.Regexp, want []string) bool {
	values := map[string]float64{}
	for _, channel := range channels {
		if family.MatchString(channel.name) {
			values[channel.name] = channel.value
		}
	}
	if len(values) != len(want) {
		return false
	}
	for _, name := range want {
		value, ok := values[name]
		if !ok || math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

// sdi12ObserveTx is observeAcquisitionTx. Two matching observations after the
// queue drained make the recipe the compatible one; three failures degrade it.
func sdi12ObserveTx(ctx context.Context, tx *farmConn, input sdi12Observation) error {
	if !hex16.MatchString(input.eui) {
		return sdi12Fail(400, "invalid_deveui")
	}
	at, ok := jsdate.Parse(input.observedAt, jsdate.ProcessZone())
	if !ok {
		return sdi12Fail(400, "invalid_timestamp")
	}
	claimed, err := sdi12Claim(ctx, tx, input.eui, input.key, "sdi12-observation")
	if err != nil || !claimed {
		return err
	}
	device, found, err := sdi12Row(ctx, tx,
		"SELECT sdi12_probe_profile, sdi12_channel_layout_json FROM devices WHERE deveui = ?", input.eui)
	if err != nil {
		return err
	}
	if !found {
		return sdi12Fail(404, "device_not_found")
	}
	deployment, exists, err := sdi12Row(ctx, tx, "SELECT * FROM sdi12_recipe_deployments WHERE deveui = ?", input.eui)
	if err != nil || !exists {
		return err
	}
	status, drained, last := deployment.Get("status"), deployment.Get("queue_drained_at"), deployment.Get("last_observed_at")
	if !drained.Truthy() || !sdi12Is(status, "queued") && !sdi12Is(status, "observed_once") {
		return nil
	}
	if !sdi12StrictlyAfter(at, drained) || last.Truthy() && !sdi12StrictlyAfter(at, last) {
		return nil
	}
	observedAt := sdi12ISO(at)
	version := sdi12Arg(deployment.Get("desired_version"))
	if sdi12Matches(input, device, deployment) {
		observed := deployment.Get("observed_count").OrEmpty().MustNumber() + 1
		if observed >= 2 {
			current, _ := sdi12Canonicalize(sdi12StoredJSON(device.Get("sdi12_channel_layout_json")))
			_, err = tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, observed_count = ?, "+
				"failed_observation_count = ?, last_observed_at = ?, last_error_code = ?, "+
				"compatible_recipe_json = desired_recipe_json, compatible_layout_json = ?, "+
				"compatible_at = ?, updated_at = ? WHERE deveui = ? AND desired_version = ? "+
				"AND status IN (?, ?) AND queue_drained_at = ?",
				"observed_compatible", sdi12Arg(jsvalue.Num(observed)), 0, observedAt, nil,
				sdi12JSON(current.layout), observedAt, observedAt, input.eui,
				version, "queued", "observed_once", sdi12Arg(drained))
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, observed_count = ?, "+
				"failed_observation_count = ?, last_observed_at = ?, last_error_code = ?, "+
				"updated_at = ? WHERE deveui = ? AND desired_version = ? AND status IN (?, ?) "+
				"AND queue_drained_at = ?",
				"observed_once", sdi12Arg(jsvalue.Num(observed)), 0, observedAt, nil, observedAt, input.eui,
				version, "queued", "observed_once", sdi12Arg(drained))
		}
		return err
	}
	failed := deployment.Get("failed_observation_count").OrEmpty().MustNumber() + 1
	next, code := "queued", any(nil)
	if failed >= 3 {
		next, code = "degraded", "acquisition_observation_failed"
	}
	_, err = tx.ExecContext(ctx, "UPDATE sdi12_recipe_deployments SET status = ?, observed_count = ?, "+
		"failed_observation_count = ?, last_observed_at = ?, last_error_code = ?, "+
		"updated_at = ? WHERE deveui = ? AND desired_version = ? AND status IN (?, ?) "+
		"AND queue_drained_at = ?",
		next, 0, sdi12Arg(jsvalue.Num(failed)), observedAt, code, observedAt, input.eui,
		version, "queued", "observed_once", sdi12Arg(drained))
	return err
}

// sdi12ObserveBestEffort is the write node's observeBestEffort outside a
// rejection: its own transaction, a failure is a bounded warning.
func (b *backend) sdi12ObserveBestEffort(ctx context.Context, input sdi12Observation) {
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		return sdi12ObserveTx(ctx, tx, input)
	})
	if err != nil {
		_, code := sdi12ProblemOf(err)
		if !sdi12BoundedCode.MatchString(code) {
			code = "unknown"
		}
		log.Printf("ingest sdi12: SDI12 recipe observation failed code=%s", code)
	}
}
