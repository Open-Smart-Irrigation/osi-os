package syncoutbox

import (
	"fmt"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type Outcome uint8

const (
	AwaitingMarks Outcome = iota
	PeerStale
	MarkFailed
	MarksSucceeded
)

// Complete returns one sync_state patch, or Undefined for no patch. Prior is
// the current lastError read at completion. At is the clock sampled before
// the first mark when all marks succeed, or the error time otherwise.
// Call after peer invalidation for HTTPFailure and after the mark callbacks
// for RequiresMarks. MarkFailed requires the actual mark error.
func (p Plan) Complete(outcome Outcome, prior jsvalue.Value, at time.Time, markErr error) jsvalue.Value {
	switch p.Phase {
	case HTTPFailure:
		return jsvalue.Obj(outboxError(at, jsvalue.Str("Outbox delivery failed"), p.httpStatus))
	case RequiresMarks:
		switch outcome {
		case PeerStale:
			return jsvalue.Obj(outboxError(at, jsvalue.Str("Outbox response context is stale"), jsvalue.Num(409)))
		case MarkFailed:
			message := markErr.Error()
			if message == "" {
				message = "Error"
			}
			return jsvalue.Obj(outboxError(at, jsvalue.Str(message), jsvalue.Nil()))
		case MarksSucceeded:
			return p.completedPatch(prior, at)
		}
	}
	return jsvalue.Value{}
}

func (p Plan) completedPatch(prior jsvalue.Value, at time.Time) jsvalue.Value {
	now := jsvalue.Str(jsdate.ISOString(at))
	fields := []jsvalue.Field{
		count("lastOutboxBatchCount", len(p.Delivered)+len(p.Rejected)),
		count("lastOutboxRetryableCount", len(p.Retryable)),
		count("lastOutboxRejectedCount", len(p.Rejected)),
		count("lastOutboxProtocolErrorCount", p.protocolErrors),
		jsvalue.Property("updatedAt", now),
	}
	if len(p.Delivered) != 0 {
		fields = append(fields, jsvalue.Property("lastOutboxDeliverySuccessAt", now))
	}
	switch {
	case len(p.issues) != 0:
		fields = append(fields, outboxError(at, boundedSummary(p.issues), p.httpStatus))
	case len(p.Rejected) != 0:
		fields = append(fields, outboxError(at, rejectionSummary(p.Rejected), p.httpStatus))
	default:
		if source := prior.Get("source"); source.Kind == jsvalue.String && source.MustString() == "outbox" {
			fields = append(fields, jsvalue.Property("lastError", jsvalue.Nil()))
		}
	}
	return jsvalue.Obj(fields...)
}

func count(key string, n int) jsvalue.Field {
	return jsvalue.Property(key, jsvalue.Num(float64(n)))
}

func outboxError(at time.Time, message, status jsvalue.Value) jsvalue.Field {
	return jsvalue.Property("lastError", jsvalue.Obj(
		jsvalue.Property("at", jsvalue.Str(jsdate.ISOString(at))),
		jsvalue.Property("source", jsvalue.Str("outbox")),
		jsvalue.Property("message", message),
		jsvalue.Property("statusCode", status),
	))
}

func rejectionSummary(rejections []Rejection) jsvalue.Value {
	type reasonCount struct {
		reason jsvalue.Value
		count  int
	}
	counts := make([]reasonCount, 0, len(rejections))
	indices := make(map[string]int)
	for _, rejection := range rejections {
		key := textKey(rejection.Reason)
		index, exists := indices[key]
		if !exists {
			index = len(counts)
			indices[key] = index
			counts = append(counts, reasonCount{reason: rejection.Reason})
		}
		counts[index].count++
	}
	slices.SortStableFunc(counts, func(a, b reasonCount) int { return b.count - a.count })
	parts := make([]jsvalue.Value, 0, len(counts))
	for _, item := range counts {
		parts = append(parts, joinText(item.reason, jsvalue.Str(fmt.Sprintf(" x%d", item.count))))
	}
	prefix := jsvalue.Str(fmt.Sprintf("%d event(s) rejected by cloud: ", len(rejections)))
	return limitSummary(joinText(prefix, boundedSummary(parts)))
}

func boundedSummary(parts []jsvalue.Value) jsvalue.Value {
	const shown = 5
	var text []uint16
	for i, part := range parts[:min(len(parts), shown)] {
		if i != 0 {
			text = append(text, ';', ' ')
		}
		text = append(text, part.Text...)
	}
	if remaining := len(parts) - shown; remaining > 0 {
		text = append(text, jsvalue.Str(fmt.Sprintf("; +%d more", remaining)).Text...)
	}
	return limitSummary(jsvalue.Value{Kind: jsvalue.String, Text: text})
}

func limitSummary(summary jsvalue.Value) jsvalue.Value {
	summary.Text = summary.Text[:min(len(summary.Text), 500)]
	return summary
}
