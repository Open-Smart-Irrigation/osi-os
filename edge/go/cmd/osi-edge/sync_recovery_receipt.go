package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const recoveryCode = "ownership_precondition_missing"
const recoveryClass = "REPAIRABLE"

var recoveryID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var recoveryISO = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)$`)

func recoveryAlias(obj jsvalue.Value, key, alias string) jsvalue.Value {
	if v := obj.Get(key); v.Truthy() {
		return v
	}
	return obj.Get(alias)
}

// Keep selection order separate from receipt order. The trimmed lookup key
// does not replace the exact event identity checked against the row.
func recoverySelection(body jsvalue.Value) ([]string, map[string]jsvalue.Value, error) {
	values := recoveryAlias(body, "eventUuids", "event_uuids").List
	if len(values) == 0 {
		return nil, nil, errors.New("at least one exact event UUID is required")
	}
	if len(values) > 100 {
		return nil, nil, errors.New("at most 100 event UUIDs may be supplied")
	}
	ids := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, v := range values {
		id := ""
		if !zoneEnvNullish(v) {
			id = jsvalue.Trim(v.MustString())
		}
		if !recoveryID.MatchString(id) {
			if id == "" {
				id = "<empty>"
			}
			return nil, nil, fmt.Errorf("invalid exact event UUID: %s", id)
		}
		if seen[id] {
			return nil, nil, fmt.Errorf("duplicate event UUID: %s", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	receipts := body.Get("receipts")
	if receipts.Kind != jsvalue.Array {
		return nil, nil, errors.New("receipts must be an array of complete receipt objects")
	}
	byID := make(map[string]jsvalue.Value)
	for _, receipt := range receipts.List {
		request := recoveryAlias(receipt, "cloudReplayRequest", "request")
		id := jsvalue.Trim(request.Get("eventUuid").OrEmpty().MustString())
		if _, exists := byID[id]; id == "" || exists {
			return nil, nil, errors.New("receipts must contain one complete receipt per selected event UUID")
		}
		byID[id] = receipt
	}
	for _, id := range ids {
		if _, ok := byID[id]; !ok || len(ids) != len(byID) {
			return nil, nil, errors.New("receipts must exactly cover the selected event UUIDs")
		}
	}
	return ids, byID, nil
}

func recoveryText(v jsvalue.Value) bool {
	return v.Kind == jsvalue.String && jsvalue.Trim(v.MustString()) != ""
}

func checkRecoveryReceipt(receipt jsvalue.Value, id, gateway string) error {
	req := recoveryAlias(receipt, "cloudReplayRequest", "request")
	resp := recoveryAlias(receipt, "cloudReplayResponse", "response")
	if req.Kind != jsvalue.Object {
		return errors.New("cloudReplayRequest must be an object")
	}
	if resp.Kind != jsvalue.Object {
		return errors.New("cloudReplayResponse must be an object")
	}
	for _, key := range []string{"eventUuid", "expectedGatewayEui", "expectedReason"} {
		if !recoveryText(req.Get(key)) {
			return fmt.Errorf("cloudReplayRequest.%s must be a non-empty string", key)
		}
	}
	for _, key := range []string{"eventUuid", "outcome", "reason", "attemptedAt"} {
		v := resp.Get(key)
		if key == "reason" && v.Kind == jsvalue.Null {
			continue
		}
		if !recoveryText(v) {
			return fmt.Errorf("cloudReplayResponse.%s must be a non-empty string", key)
		}
	}
	n := resp.Get("replayAttemptCount")
	if n.Kind != jsvalue.Number || n.Num < 0 || n.Num > 9007199254740991 || math.Trunc(n.Num) != n.Num {
		return errors.New("cloudReplayResponse.replayAttemptCount must be a nonnegative integer")
	}
	stamp := resp.Get("attemptedAt").MustString()
	if _, ok := jsdate.Parse(stamp, time.UTC); !recoveryISO.MatchString(stamp) || !ok {
		return errors.New("cloudReplayResponse.attemptedAt must be an ISO timestamp")
	}
	if outcome := resp.Get("outcome").MustString(); outcome != "APPLIED" && outcome != "ALREADY_APPLIED" {
		return fmt.Errorf("cloudReplayResponse.outcome is not recoverable: %s", outcome)
	}
	if req.Get("eventUuid").MustString() != id || resp.Get("eventUuid").MustString() != id {
		return errors.New("receipt eventUuid does not match the selected outbox row")
	}
	if upperTrim(req.Get("expectedGatewayEui").MustString()) != upperTrim(gateway) {
		return errors.New("receipt expectedGatewayEui does not match the selected outbox row")
	}
	if req.Get("expectedReason").MustString() != recoveryCode {
		return errors.New("receipt expectedReason does not match the selected rejection code")
	}
	return nil
}
