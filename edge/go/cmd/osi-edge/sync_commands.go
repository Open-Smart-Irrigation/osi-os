package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Only aggregate flow state is visible to diagnostics. Commands remain with
// the explicit caller. Receipt alone is not proof of application.
type commandDiagnostics struct {
	at        string
	count     int
	lastError jsvalue.Value
}

func (d *outboxDelivery) addCommandDiagnostics(state *jsvalue.Value) {
	d.mu.Lock()
	info := d.commands
	d.mu.Unlock()
	if info.at != "" {
		state.Set(jsvalue.Property("lastPendingCommandPollSuccessAt", jsvalue.Str(info.at)))
		state.Set(jsvalue.Property("lastPendingCommandCount", jsvalue.Num(float64(info.count))))
		state.Set(jsvalue.Property("updatedAt", jsvalue.Str(info.at)))
	}
	if info.lastError.Kind == jsvalue.Object {
		state.Set(jsvalue.Property("lastError", info.lastError))
	}
}

func (info *commandDiagnostics) failure(at time.Time, source, message string, code int) jsvalue.Value {
	status := jsvalue.Nil()
	if code >= 0 {
		status = jsvalue.Num(float64(code))
	}
	info.lastError = jsvalue.Obj(jsvalue.Property("at", jsvalue.Str(jsdate.ISOString(at))), jsvalue.Property("source", jsvalue.Str(source)), jsvalue.Property("message", jsvalue.Str(message)), jsvalue.Property("statusCode", status))
	return jsvalue.Obj(jsvalue.Property("lastError", info.lastError))
}

type commandPollResult struct {
	peer dispatchPeer
	outboxResult
	normal, workStatus []jsvalue.Value
	// sources keeps each ordinary command as the cloud sent it, for the
	// bound validator, which must not read the merged item.
	sources []jsvalue.Value
	// fence is this poll's generation; its commands are fenced by an
	// account change only (jobFence.accountCurrent).
	fence jobFence
}

func commandFirst(values ...jsvalue.Value) jsvalue.Value {
	for _, v := range values {
		if v.Truthy() {
			return v
		}
	}
	return jsvalue.Nil()
}

func pendingEnvelope(cmd jsvalue.Value) (merged jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	if cmd.Kind != jsvalue.Object {
		return merged, errors.New("invalid command")
	}
	raw := cmd.Get("payload")
	if raw.Kind != jsvalue.Object {
		raw = jsvalue.Obj()
	}
	id := cmd.Get("commandId")
	if id.Kind == jsvalue.Null || id.Kind == jsvalue.Undefined {
		id = cmd.Get("command_id")
	}
	kind := jsvalue.Str(upperTrim(commandFirst(cmd.Get("commandType"), cmd.Get("command_type")).OrEmpty().MustString()))
	effect := commandFirst(cmd.Get("effectKey"), cmd.Get("effect_key"), raw.Get("effectKey"), raw.Get("effect_key"))
	envelope := jsvalue.Obj(jsvalue.Property("commandId", id), jsvalue.Property("eventUuid", cmd.Get("eventUuid")), jsvalue.Property("commandType", kind),
		jsvalue.Property("aggregateType", cmd.Get("aggregateType")), jsvalue.Property("aggregateKey", cmd.Get("aggregateKey")), jsvalue.Property("appliedSyncVersion", cmd.Get("appliedSyncVersion")),
		jsvalue.Property("actorUserUuid", commandFirst(cmd.Get("actorUserUuid"), cmd.Get("actor_user_uuid"))), jsvalue.Property("effectKey", effect), jsvalue.Property("payload", raw))
	merged = jsvalue.Obj(slices.Clone(raw.Fields)...)
	merged.Set(jsvalue.Property("commandId", id))
	merged.Set(jsvalue.Property("commandType", kind))
	merged.Set(jsvalue.Property("command_type", kind))
	for _, key := range []string{"eventUuid", "aggregateType", "aggregateKey", "appliedSyncVersion", "leaseGrantedAt", "leaseExpiresAt", "leasedToGateway"} {
		merged.Set(jsvalue.Property(key, cmd.Get(key)))
	}
	merged.Set(jsvalue.Property("effectKey", effect))
	merged.Set(jsvalue.Property("_pendingCommandEnvelope", envelope))
	if kind.MustString() == "" {
		if action := upperTrim(merged.Get("action").OrEmpty().MustString()); action != "" {
			merged.Set(jsvalue.Property("commandType", jsvalue.Str(action)))
			merged.Set(jsvalue.Property("command_type", jsvalue.Str(action)))
		}
	}
	if alias := merged.Get("command_id"); alias.Kind == jsvalue.Null || alias.Kind == jsvalue.Undefined {
		merged.Set(jsvalue.Property("command_id", id))
	}
	return merged, nil
}

func commandPaused(prior jsvalue.Value) bool {
	return prior.Get("gatewayMigrationPaused").Truthy() || prior.Get("gatewayMigrationPendingBootstrap").Truthy() || prior.Get("gatewayMigrationInProgress").Truthy()
}

func commandEndpoint(target refreshTarget, path string) string {
	return strings.TrimSuffix(jsvalue.Trim(target.url), "/") + "/api/v1/sync/gateways/" + target.peer.gateway + path
}

func (b *backend) runCommandPoll(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result commandPollResult, err error) {
	if tr == nil || commandPaused(prior) {
		return result, nil
	}
	d := &b.outboxDelivery
	fence := b.fences.start("sync-pending-commands")
	var target refreshTarget
	err = b.db.withReadSnapshot(ctx, func(db farmReadQueries) error {
		var e error
		target, e = readRefreshTarget(ctx, db)
		return e
	})
	if err != nil || target.peer.token == "" {
		return result, err
	}
	if !fence.current() || diagnosticRestartPending() {
		return result, nil
	}
	code, body := syncJSONRequest(ctx, tr, http.MethodGet, commandEndpoint(target, "/pending-commands"), target.peer.token, nil, true)
	b.writes.RLock()
	defer b.writes.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !fence.current() {
		return result, nil
	}
	current, err := readRefreshTarget(ctx, b.db)
	if err != nil || current != target {
		return result, err
	}
	at := clock()
	const source = "pending-commands"
	if code < 200 || code >= 300 {
		result.patch = d.commands.failure(at, source, "Pending command poll failed", code)
		return result, nil
	}
	if body.Kind != jsvalue.Array {
		body = body.Get("commands")
	}
	if body.Kind != jsvalue.Array {
		result.patch = d.commands.failure(at, source, "Unexpected pending command response", -1)
		return result, nil
	}
	for _, cmd := range body.List {
		payload, e := pendingEnvelope(cmd)
		if e != nil {
			result.normal, result.workStatus, result.sources = nil, nil, nil
			result.patch = d.commands.failure(at, source, "Unexpected pending command response", -1)
			return result, nil
		}
		if payload.Get("commandType").MustString() == "WORK_REQUEST_STATUS" {
			result.workStatus = append(result.workStatus, payload)
		} else {
			result.normal = append(result.normal, payload)
			result.sources = append(result.sources, cmd)
		}
	}
	stamp := jsdate.ISOString(at)
	result.peer, result.fence = dispatchPeerOf(target), fence
	d.commands.at, d.commands.count = stamp, len(body.List)
	result.patch = jsvalue.Obj(jsvalue.Property("lastPendingCommandPollSuccessAt", jsvalue.Str(stamp)), jsvalue.Property("lastPendingCommandCount", jsvalue.Num(float64(len(body.List)))), jsvalue.Property("updatedAt", jsvalue.Str(stamp)))
	previous := d.commands.lastError
	if previous.Kind != jsvalue.Object {
		previous = prior.Get("lastError")
	}
	if s := previous.Get("source"); s.Kind == jsvalue.String && s.MustString() == source {
		d.commands.lastError = jsvalue.Nil()
		result.patch.Set(jsvalue.Property("lastError", jsvalue.Nil()))
	}
	return result, nil
}
