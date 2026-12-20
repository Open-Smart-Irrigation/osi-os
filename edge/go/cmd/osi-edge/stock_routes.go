package main

import (
	"crypto/rand"
	"log"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// wireStockRoutes opens the gated routes that need only local state (the
// raw sensor download, today's liters, outbox recovery, the WATERMARK
// calibration writes, the support snapshot and filing) and, once wireCloud
// has run, the Chameleon refresh over the cloud jobs' transport. It also binds
// the projection publisher the conditional policy writes notify after their
// commit. The Field testing download and manual sync stay closed.
// eventTraceNow is the wall clock outside the trace build.
func wireStockRoutes(b *backend) {
	b.rawCSVNow = func() time.Time { return eventTraceNow() }
	b.todayLitersNow = func() time.Time { return eventTraceNow().In(jsdate.ProcessZone()) }
	b.recoveryNow = func() time.Time { return eventTraceNow() }
	b.watermarkWrites = true
	if j := b.cloudJobs; j != nil && j.transport != nil {
		b.chameleonRefresh = &chameleonRefreshAdapter{transport: j.transport, now: chameleonRefreshClock}
	}
	b.supportReads = &supportRuntime{
		now:       eventTraceNow,
		requestID: uuid.NewString,
		entropy: func() [32]byte {
			var seed [32]byte
			rand.Read(seed[:])
			return seed
		},
		env: stockSupportEnv(),
		// The System Admin tab never sets flow.sync_state, flow.gateway_health
		// or flow.guiVersion.
		flow:        jsvalue.Obj(),
		globals:     jsvalue.Obj(),
		liveGlobals: b.stockGlobals,
	}
	b.projections = stockPolicyPublisher(b)
	if b.ingest != nil {
		b.ingest.OnError = func(name string, err error) { b.errorCounts.record(name, err, eventTraceNow()) }
	}
}

// stockPolicyPublisher is what the 0.9 policy route hands notifyProjectionKeys
// (flows.json conditional-policy-route-fn notifyProjection, api.js
// notifyAfterCommit): as_of from the wall clock, no qualification provider,
// and the runtime clock status as a diagnostic. checkValveObservationClock
// is that status for the same marker and rejection files, and like
// runtimeClockStatus it writes or clears the records. A failed publication leaves the committed write and its
// reply alone and is only logged, as node.warn does.
func stockPolicyPublisher(b *backend) *policyPublisher {
	return &policyPublisher{
		now: eventTraceNow,
		clock: func() jsvalue.Value {
			reason := b.checkValveObservationClock().reason
			return jsvalue.Obj(jsvalue.Property("trusted", jsvalue.Bool(reason == "trusted")), jsvalue.Property("reason", jsvalue.Str(reason)))
		},
		warn: func(err error) { log.Printf("conditional projection notification remains pending: %v", err) },
	}
}

// stockGlobals is the Node-RED global context the support snapshot reads:
// error_counts (Record Error) and edge_health (the heartbeat's health
// refresher), each absent until first written.
func (b *backend) stockGlobals() jsvalue.Value {
	globals := b.errorCounts.globals()
	if j := b.cloudJobs; j != nil {
		if at, fields, ok := j.heartbeat.snapshot(); ok {
			health := jsvalue.Obj(jsvalue.Property("at", jsvalue.Num(at)))
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				health.Set(jsvalue.Property(key, fields[key]))
			}
			globals.Set(jsvalue.Property("edge_health", health))
		}
	}
	return globals
}

// stockSupportEnv is the part of the process environment the support
// snapshot reads, as env.get sees it: an unset variable is absent.
func stockSupportEnv() jsvalue.Value {
	return presentEnv("DEVICE_EUI", "GATEWAY_DEVICE_EUI", "FIRMWARE_VERSION", "BUILD_VERSION", "EDGE_BUILD_VERSION",
		"DEVICE_EUI_SOURCE", "DEVICE_EUI_CONFIDENCE", "DEVICE_EUI_LAST_VERIFIED_AT")
}

// presentEnv copies the named variables that are set, in the order given;
// an empty value is kept and an unset one stays absent.
func presentEnv(keys ...string) jsvalue.Value {
	env := jsvalue.Obj()
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env.Set(jsvalue.Property(key, jsvalue.Str(value)))
		}
	}
	return env
}
