package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"regexp"
	"time"

	"modernc.org/sqlite"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

var policyPath = regexp.MustCompile(`^/api/irrigation-zones/[0-9A-Fa-f-]+/irrigation-policy(?:/(decisions|pause|retry-valve))?$`)

type policyAccess struct {
	actor  zoneActor
	scoped bool
	id     int64
	uuid   storedValue
}

type policyProblem struct {
	*scheduleError
	affected []jsvalue.Value
}

func policyRefusal(status int, code, msg string, details jsvalue.Value, ids ...string) error {
	e := &policyProblem{scheduleError: &scheduleError{status: status, code: code, message: msg, details: details}}
	for _, id := range ids {
		e.affected = append(e.affected, jsvalue.Str(id))
	}
	return e
}

func policyErrorReply(w http.ResponseWriter, err error, outer bool) {
	p := jsvalue.Property
	var problem *policyProblem
	var failure *scheduleError
	var affected []jsvalue.Value
	switch {
	case errors.As(err, &problem):
		failure, affected = problem.scheduleError, problem.affected
	case errors.As(err, &failure):
	default:
		code, message := policyErrorCode(err)
		if code == "" {
			code = "policy_error"
			if outer {
				code = "policy_route_error"
			}
		}
		failure = scheduleRefusal(500, code, message)
	}
	code := jsvalue.Str(failure.code)
	body := jsvalue.Obj(p("error", code), p("reason", code))
	if failure.message != "" {
		body.Set(p("message", jsvalue.Str(failure.message)))
	}
	if failure.details.Kind != jsvalue.Undefined {
		body.Set(p("details", failure.details))
	}
	if !outer {
		body.Set(p("affected_ids", jsvalue.Arr(affected...)))
	}
	sendJSON(w, failure.status, body)
}

// policyErrorCode is `error.code` and `error.message` of what 0.9 throws: a
// node-sqlite3 error carries its SQLITE_* name and "SQLITE_X: detail", a
// dispatch errorWithCode its code, parseControl conditional_control_malformed.
// Any other error has no code.
func policyErrorCode(err error) (string, string) {
	var dbError *sqlite.Error
	var coded valveCodedError
	switch {
	case errors.As(err, &dbError):
		message := zoneDBMessage(err)
		if code := jsErrorCode(message); code != "write_failed" {
			return code, message
		}
		return "", message
	case errors.As(err, &coded):
		return coded.code, coded.message
	case errors.Is(err, errPlanControlMalformed):
		return "conditional_control_malformed", "conditional_control_malformed"
	}
	return "", err.Error()
}

func (b *backend) policyOperation(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	ctx := context.WithoutCancel(r.Context())
	write := r.Method == "POST" || r.Method == "PUT"
	if write {
		b.writes.RLock()
		defer b.writes.RUnlock()
	}
	session, failure := b.zoneBearer(r)
	if failure != nil {
		policyErrorReply(w, scheduleRefusal(failure.Status, "policy_route_error", failure.Message), true)
		return
	}
	a := policyAccess{scoped: scopedAccess()}
	var disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT id,user_uuid,role,disabled_at FROM users WHERE id=? AND username=?", session.UserID, session.Username.MustString()).Scan(&a.actor.id, &a.actor.uuid, &a.actor.role, &disabled)
	if errors.Is(err, sql.ErrNoRows) || disabled.truthy() {
		err = scheduleRefusal(403, "forbidden", "")
	}
	if err == nil && a.scoped {
		user, problem := assertFreshRole(ctx, b.db, a.actor.uuid, a.actor.role)
		if problem != nil {
			err = scheduleRefusal(problem.status, "policy_route_error", problem.message)
		} else if write && !scopeCanMutate(user.role) {
			err = scheduleRefusal(403, "forbidden", "")
		}
	}
	raw := jsvalue.Trim(path["id"])
	if err == nil {
		a.uuid = storedOf(raw)
		if n := jsvalue.Str(raw).MustNumber(); raw != "" && math.Trunc(n) == n && !math.IsInf(n, 0) {
			err = b.db.QueryRowContext(ctx, "SELECT zone_uuid FROM irrigation_zones WHERE id=? AND deleted_at IS NULL", n).Scan(&a.uuid)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !a.uuid.truthy() {
				err = scheduleRefusal(404, "zone_not_found", "")
			}
		}
	}
	if err == nil && a.scoped {
		user, problem := assertFreshZoneAccess(ctx, b.db, a.actor.uuid, a.uuid)
		if problem != nil {
			err = scheduleRefusal(problem.status, "policy_route_error", problem.message)
		} else if write && !scopeCanMutate(user.role) {
			err = scheduleRefusal(403, "forbidden", "")
		}
	}
	if err != nil {
		policyErrorReply(w, err, true)
		return
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	match := policyPath.FindStringSubmatch(requestTargetPath(r))
	if match == nil {
		policyErrorReply(w, scheduleRefusal(404, "not_found", "policy route not found"), true)
		return
	}
	if write && r.ContentLength > 256*1024 {
		policyErrorReply(w, scheduleRefusal(413, "body_too_large", "request body exceeds 256 KiB"), false)
		return
	}
	var eui string
	if match[1] == "retry-valve" {
		v := body.Value.Get("device_eui")
		if !v.Truthy() {
			v = body.Value.Get("deveui")
		}
		eui = jsvalue.Upper(jsvalue.Trim(v.MustString()))
		if !hex16.MatchString(eui) {
			err = scheduleRefusal(422, "invalid_device_eui", "device_eui must be 16 hexadecimal characters")
		} else if body.Value.Get("generation").Kind != jsvalue.Undefined {
			err = policyRefusal(400, "unsupported_generation", "hardware generation is persisted on the valve and cannot be selected by the request", jsvalue.Value{}, eui)
		}
	}
	if err == nil {
		a.id, a.uuid, err = policyZone(ctx, b.db, jsvalue.Str(raw))
	}
	if err == nil && write {
		err = a.bind(ctx, b.db, body.Value)
	}
	if err == nil {
		err = a.authorize(ctx, b.db, write)
	}
	var result jsvalue.Value
	if err == nil {
		switch match[1] {
		case "":
			switch r.Method {
			case "GET":
				result, err = b.readPolicyEditor(ctx, a, time.Now())
			case "PUT":
				result, err = b.editPolicy(ctx, a, body.Value)
			default:
				err = scheduleRefusal(405, "method_not_allowed", "method not allowed")
			}
		case "decisions":
			if r.Method != "GET" {
				err = scheduleRefusal(405, "method_not_allowed", "method not allowed")
			} else {
				result, err = policyDecisions(ctx, b.db, a.uuid.jsString(), r.URL.Query())
			}
		case "pause":
			result, err = b.pausePolicy(ctx, a, body.Value.Get("expected_policy_version"))
		case "retry-valve":
			result, err = b.retryPolicyValve(ctx, a, eui)
		}
	}
	if err != nil {
		policyErrorReply(w, err, false)
		return
	}
	status := 200
	if write {
		status = int(result.Get("status").Num)
	}
	sendJSON(w, status, result)
}

func policyZone(ctx context.Context, db scheduleQueryer, v jsvalue.Value) (int64, storedValue, error) {
	if v.Kind == jsvalue.Object || v.Kind == jsvalue.Array {
		obj := v
		v = obj.Get("zone_uuid")
		if !v.Truthy() {
			v = obj.Get("id")
		}
	}
	var id int64
	var uuid storedValue
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined || v.Kind == jsvalue.String && !v.Truthy() {
		return 0, uuid, scheduleRefusal(400, "zone_required", "zone id or zone_uuid is required")
	}
	field, arg := "zone_uuid", any(v.MustString())
	if n := v.MustNumber(); math.Trunc(n) == n && !math.IsInf(n, 0) && jsvalue.Trim(v.MustString()) != "" {
		field, arg = "id", n
	}
	err := db.QueryRowContext(ctx, "SELECT id,zone_uuid FROM irrigation_zones WHERE "+field+"=? AND deleted_at IS NULL", arg).Scan(&id, &uuid)
	if errors.Is(err, sql.ErrNoRows) {
		err = scheduleRefusal(404, "zone_not_found", "irrigation zone was not found")
	}
	return id, uuid, err
}

func (a policyAccess) bind(ctx context.Context, db scheduleQueryer, body jsvalue.Value) error {
	p := jsvalue.Property
	for _, source := range []struct {
		name  string
		value jsvalue.Value
	}{{"request", body}, {"policy", body.Get("policy")}} {
		for _, key := range []string{"zone_uuid", "zone_id", "zoneRef"} {
			v := source.value.Get(key)
			if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined || v.Kind == jsvalue.String && !v.Truthy() {
				continue
			}
			id, uuid, err := policyZone(ctx, db, v)
			if err != nil {
				return err
			}
			if id != a.id || !storedStrictEqual(uuid, a.uuid) {
				details := jsvalue.Obj(p("route", jsvalue.Obj(p("id", jsvalue.Num(float64(a.id))), p("zone_uuid", a.uuid.json()))), p("supplied", jsvalue.Obj(p("field", jsvalue.Str(source.name+"."+key)), p("value", v))))
				return policyRefusal(409, "zone_identity_conflict", "request zone identity does not match the authorized route zone", details, a.uuid.jsString(), uuid.jsString())
			}
		}
	}
	return nil
}

func (a policyAccess) authorize(ctx context.Context, db scheduleQueryer, write bool) error {
	var owner int64
	var uuid storedValue
	err := db.QueryRowContext(ctx, "SELECT user_id,zone_uuid FROM irrigation_zones WHERE id=? AND deleted_at IS NULL", a.id).Scan(&owner, &uuid)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !storedStrictEqual(uuid, a.uuid) {
		return scheduleRefusal(404, "zone_not_found", "irrigation zone was deleted")
	}
	if err != nil {
		return err
	}
	if a.scoped {
		user, problem := assertFreshZoneAccess(ctx, db, a.actor.uuid, a.uuid)
		if problem != nil {
			return scheduleRefusal(problem.status, "policy_error", problem.message)
		}
		if write && !scopeCanMutate(user.role) {
			return scheduleRefusal(403, "forbidden", "viewer cannot edit irrigation policy")
		}
	} else {
		if write && a.actor.role.is("viewer") {
			return scheduleRefusal(403, "forbidden", "viewer cannot edit irrigation policy")
		}
		if owner != a.actor.id {
			return scheduleRefusal(403, "forbidden", "zone is owned by another user")
		}
	}
	return nil
}
