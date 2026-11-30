// Package syncoutbox projects response classification and completion for the
// pinned Node-RED sync-outbox-mark function.
package syncoutbox

import (
	"fmt"
	"math"

	"osi-edge/internal/jsvalue"
)

type Phase uint8

const (
	NoEffect Phase = iota
	HTTPFailure
	RequiresMarks
)

type Rejection struct {
	ID          jsvalue.Value
	Code, Class string
	Reason      jsvalue.Value
}

// Plan holds the marks in execution order: one delivered group, one mark per
// terminal rejection, then one retryable group. Classification performs no I/O.
type Plan struct {
	Phase     Phase
	Delivered []jsvalue.Value
	Rejected  []Rejection
	Retryable []jsvalue.Value

	httpStatus     jsvalue.Value
	protocolErrors int
	issues         []jsvalue.Value
}

// Classify takes the decoded HTTP status, the sent event IDs and the decoded
// response payload. An error represents a function exception before any marks.
func Classify(statusCode, requestedIDs, payload jsvalue.Value, rejectionPolicyAvailable bool) (Plan, error) {
	plan := Plan{httpStatus: jsvalue.Nil()}
	if statusCode.Kind == jsvalue.Number && !math.IsInf(statusCode.Num, 0) && math.Trunc(statusCode.Num) == statusCode.Num {
		plan.httpStatus = statusCode
	}
	if plan.httpStatus.Kind == jsvalue.Null || statusCode.Num < 200 || statusCode.Num >= 300 {
		plan.Phase = HTTPFailure
		return plan, nil
	}
	if requestedIDs.Kind != jsvalue.Array || len(requestedIDs.List) == 0 {
		return plan, nil
	}

	requested := make([]jsvalue.Value, 0, len(requestedIDs.List))
	requestedSet := make(map[string]bool, len(requestedIDs.List))
	hasDuplicate := false
	for _, raw := range requestedIDs.List {
		id, err := raw.StringValue()
		if err != nil {
			return Plan{}, err
		}
		key := textKey(id)
		if requestedSet[key] {
			hasDuplicate = true
		}
		requestedSet[key] = true
		requested = append(requested, id)
	}

	results := payload.Get("results")
	if results.Kind != jsvalue.Array {
		results = payload.Get("eventResults")
	}
	if results.Kind == jsvalue.Array {
		if err := plan.classifyResults(requested, requestedSet, results.List, rejectionPolicyAvailable); err != nil {
			return Plan{}, err
		}
	} else {
		plan.Retryable = requested
		plan.protocolErrors = len(requested)
		plan.issues = []jsvalue.Value{jsvalue.Str("protocol_response_missing_results")}
	}
	if hasDuplicate {
		if err := plan.checkDisjoint(); err != nil {
			return Plan{}, err
		}
	}
	plan.Phase = RequiresMarks
	return plan, nil
}

func (p Plan) checkDisjoint() error {
	rejected := make([]jsvalue.Value, 0, len(p.Rejected))
	for _, item := range p.Rejected {
		rejected = append(rejected, item.ID)
	}
	classified := make(map[string]bool)
	for _, group := range [][]jsvalue.Value{p.Delivered, rejected, p.Retryable} {
		for _, id := range group {
			key := textKey(id)
			if classified[key] {
				return fmt.Errorf("sync-outbox-mark: event %s classified into more than one disposition group", id.MustString())
			}
			classified[key] = true
		}
	}
	return nil
}

func (p *Plan) classifyResults(requested []jsvalue.Value, requestedSet map[string]bool, results []jsvalue.Value, rejectionPolicyAvailable bool) (err error) {
	defer jsvalue.CatchConversion(&err)
	grouped := make(map[string][]jsvalue.Value, len(requested))
	seenUnrequested := make(map[string]bool)
	var unrequested []jsvalue.Value
	for _, result := range results {
		id := firstTruthy(result.Get("eventUuid"), result.Get("event_uuid"), jsvalue.Str("")).TrimmedString()
		if !id.Truthy() {
			p.protocolIssue("protocol_response_malformed_result")
			continue
		}
		key := textKey(id)
		if requestedSet[key] {
			grouped[key] = append(grouped[key], result)
		} else if !seenUnrequested[key] {
			seenUnrequested[key] = true
			unrequested = append(unrequested, id)
		}
	}
	for _, id := range unrequested {
		p.protocolIssue("protocol_response_unrequested_result:", id)
	}
	for _, id := range requested {
		p.classifyResult(id, grouped[textKey(id)], rejectionPolicyAvailable)
	}
	return nil
}

func (p *Plan) classifyResult(id jsvalue.Value, matches []jsvalue.Value, rejectionPolicyAvailable bool) {
	switch len(matches) {
	case 0:
		p.retryProtocol("protocol_response_missing_result:", id)
	case 1:
		result := matches[0]
		switch result.Get("status").OrEmpty().TrimmedString().UpperCase().MustString() {
		case "APPLIED", "DUPLICATE":
			p.Delivered = append(p.Delivered, id)
		case "REJECTED":
			rejection, recognized := classifyRejection(id, result, rejectionPolicyAvailable)
			if recognized {
				p.Rejected = append(p.Rejected, rejection)
			} else {
				p.retryProtocol("protocol_response_malformed_rejection:", id)
			}
		case "RETRYABLE_ERROR":
			p.Retryable = append(p.Retryable, id)
		default:
			p.retryProtocol("protocol_response_malformed_result:", id)
		}
	default:
		p.retryProtocol("protocol_response_duplicate_result:", id)
	}
}

func (p *Plan) retryProtocol(issue string, id jsvalue.Value) {
	p.Retryable = append(p.Retryable, id)
	p.protocolIssue(issue, id)
}

func (p *Plan) protocolIssue(prefix string, parts ...jsvalue.Value) {
	p.protocolErrors++
	p.issues = append(p.issues, joinText(append([]jsvalue.Value{jsvalue.Str(prefix)}, parts...)...))
}

func classifyRejection(id, result jsvalue.Value, available bool) (Rejection, bool) {
	if !available {
		return Rejection{}, false
	}
	code := firstTruthy(result.Get("rejectionCode"), result.Get("rejection_code"), jsvalue.Str("")).TrimmedString().MustString()
	class := firstTruthy(result.Get("rejectionClass"), result.Get("rejection_class"), jsvalue.Str("")).TrimmedString().UpperCase().MustString()
	var expected string
	switch code {
	case "ownership_precondition_missing":
		expected = "REPAIRABLE"
	case "ownership_mismatch", "missing_event_uuid", "unknown_op", "invalid_payload",
		"integrity_violation", "stale_sync_version", "equal_version_payload_conflict", "irrigation_event_identity_collision":
		expected = "PERMANENT"
	default:
		// parent_missing is RETRYABLE in the rejection helper and is not
		// accepted as a terminal REJECTED response.
		return Rejection{}, false
	}
	if class != expected {
		return Rejection{}, false
	}
	fallback := jsvalue.Str("rejected")
	reason := firstTruthy(result.Get("reason"), result.Get("error"), result.Get("message"), fallback).TrimmedString()
	return Rejection{ID: id, Code: code, Class: class, Reason: firstTruthy(reason, fallback)}, true
}

func firstTruthy(values ...jsvalue.Value) jsvalue.Value {
	for _, value := range values[:len(values)-1] {
		if value.Truthy() {
			return value
		}
	}
	return values[len(values)-1]
}

// textKey uses the canonical JSON encoding of a string so lone surrogates
// remain distinct. Stringify cannot fail on string values.
func textKey(value jsvalue.Value) string {
	encoded, _ := jsvalue.Stringify(value)
	return string(encoded)
}

func joinText(parts ...jsvalue.Value) jsvalue.Value {
	var text []uint16
	for _, part := range parts {
		text = append(text, part.Text...)
	}
	return jsvalue.Value{Kind: jsvalue.String, Text: text}
}
