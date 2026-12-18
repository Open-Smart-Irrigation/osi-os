package main

import (
	"context"
	"errors"
	"strings"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// State belongs to the caller, like sync_state in the force flow. A
// failed migration still returns a paused state. Only bootstrap can
// acknowledge a completed migration.
type forcePreparation struct {
	state, identity jsvalue.Value
	installation    string
	migrated        bool
	trigger         string // runGatewayMigrationPreflight's trigger
}

func (b *backend) forcePreflight(ctx context.Context, prior jsvalue.Value) (forcePreparation, error) {
	return b.gatewayPreflight(ctx, prior, "force-sync")
}

// gatewayPreflight is requireStableGatewayIdentity followed by
// runGatewayMigrationPreflight for trigger ("force-sync" or "bootstrap").
func (b *backend) gatewayPreflight(ctx context.Context, prior jsvalue.Value, trigger string) (out forcePreparation, err error) {
	out.trigger = trigger
	a := b.accountChanges
	if a == nil || a.io == nil || a.now == nil {
		return out, errors.New("offline account adapter required")
	}
	p := jsvalue.Property
	out.state = jsvalue.Obj(append([]jsvalue.Field(nil), prior.Fields...)...)
	at := jsdate.ISOString(a.now())
	out.state.Set(p("updatedAt", jsvalue.Str(at)))
	blocked := func(text string) (forcePreparation, error) {
		out.state.Set(p("lastError", jsvalue.Obj(p("at", jsvalue.Str(at)), p("source", jsvalue.Str("gateway-identity")), p("message", jsvalue.Str(text)), p("statusCode", jsvalue.Num(503)))))
		return out, &accountChangeError{status: 503, reason: "gateway-identity", text: text}
	}
	const restarting = "Gateway identity is being applied. The central hub will restart before syncing."
	if a.active.Load() {
		return blocked(restarting)
	}
	a.ioMu.Lock()
	defer a.ioMu.Unlock()
	journal, e := a.io.loadJournal()
	if e != nil || journal != nil || a.io.restartQueued() || a.active.Load() || diagnosticRestartPending() {
		return blocked(restarting)
	}
	g := diagnosticGateway()
	confidence := g.Get("confidence")
	if !confidence.Truthy() {
		confidence = jsvalue.Str("provisional")
	}
	out.identity = jsvalue.Obj(p("currentEui", g.Get("currentEui")), p("source", g.Get("source")), p("confidence", confidence), p("lastVerifiedAt", g.Get("lastVerifiedAt")), p("linkGatewayDeviceEui", g.Get("linkGatewayDeviceEui")))
	for _, key := range []string{"CurrentEui", "Source", "Confidence", "LastVerifiedAt", "LinkGatewayDeviceEui"} {
		out.state.Set(p("gatewayIdentity"+key, out.identity.Get(jsvalue.Lower(key[:1])+key[1:])))
	}
	current := g.Get("currentEui").OrEmpty().MustString()
	if current == "" {
		return blocked("Gateway identity is not configured yet")
	}
	if confidence.MustString() == "provisional" {
		return blocked("Gateway identity is not ready yet. Wait for ChirpStack gateway detection before syncing.")
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	old := migrationEUIs(prior.Get("gatewayMigrationPreviousGatewayDeviceEuis").List, current)
	last := diagnosticEUI(prior.Get("gatewayMigrationLastTo").OrEmpty().MustString())
	if prior.Get("gatewayMigrationPendingBootstrap").Truthy() && last.MustString() == current && len(old.List) > 0 {
		out.state.Set(p("gatewayMigrationInProgress", jsvalue.Bool(false)))
		out.state.Set(p("gatewayMigrationPaused", jsvalue.Bool(true)))
	} else {
		old = jsvalue.Value{}
		err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			var e error
			old, e = out.discover(ctx, tx, current)
			if e != nil || len(old.List) == 0 {
				return e
			}
			return migrateGatewayTx(ctx, tx, current, old, at)
		})
		out.state.Set(p("gatewayMigrationInProgress", jsvalue.Bool(false)))
		if old.Kind == jsvalue.Array && len(old.List) > 0 {
			out.recordMigration(old, current, at, err)
		}
		if err != nil {
			return out, err
		}
	}
	// Installation history follows the migration commit. Retain the retry
	// state if this second transaction fails after structural rows moved.
	peer := accountPeer{gateway: current}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if e := peer.ensureInstallation(ctx, tx, at, append([]jsvalue.Value{}, old.List...)); e != nil {
			return e
		}
		var raw string
		if e := tx.QueryRowContext(ctx, "SELECT previous_gateway_device_euis_json FROM installation_identity WHERE singleton_id=1").Scan(&raw); e != nil {
			return e
		}
		history, e := jsvalue.Parse([]byte(raw))
		if e != nil {
			return e
		}
		out.identity.Set(p("previousGatewayDeviceEuis", history))
		out.identity.Set(p("migrationPendingBootstrap", jsvalue.Bool(len(old.List) > 0)))
		out.installation = peer.installation
		return nil
	})
	return out, err
}

func migrationEUIs(values []jsvalue.Value, current string) jsvalue.Value {
	list := jsvalue.Arr()
	seen := map[string]bool{current: true}
	for _, v := range values {
		e := diagnosticEUI(v.OrEmpty().MustString())
		if e.Kind == jsvalue.String && !seen[e.MustString()] {
			seen[e.MustString()] = true
			list.List = append(list.List, e)
		}
	}
	return list
}

func migrationArgs(old jsvalue.Value) []any {
	args := make([]any, len(old.List))
	for i, v := range old.List {
		args[i] = v.MustString()
	}
	return args
}

func (m *forcePreparation) discover(ctx context.Context, tx *farmConn, current string) (jsvalue.Value, error) {
	p := jsvalue.Property
	sources, rejected, old := jsvalue.Arr(), jsvalue.Arr(), jsvalue.Arr()
	seen := map[string]bool{}
	for _, table := range []string{"irrigation_zones", "devices", "gateway_locations"} {
		var rows []jsvalue.Value
		var err error
		if table != "gateway_locations" {
			rows, err = queryValues(ctx, tx, "SELECT gateway_device_eui FROM "+table+" WHERE deleted_at IS NULL AND gateway_device_eui IS NOT NULL AND gateway_device_eui<>''")
		} else if len(old.List) > 0 {
			rows, err = queryValues(ctx, tx, "SELECT gateway_device_eui FROM gateway_locations WHERE gateway_device_eui IN ("+journalPlaceholders(len(old.List))+")", migrationArgs(old)...)
		}
		if err != nil {
			return jsvalue.Value{}, err
		}
		candidates, bad := jsvalue.Arr(), jsvalue.Arr()
		for _, row := range rows {
			raw := jsvalue.Trim(row.Get("gateway_device_eui").MustString())
			if raw == "" {
				continue
			}
			if diagnosticEUI(raw).Kind != jsvalue.String {
				bad.List = append(bad.List, jsvalue.Str(raw))
				if !seen[raw] {
					rejected.List = append(rejected.List, jsvalue.Str(raw))
					seen[raw] = true
				}
				continue
			}
			candidates.List = append(candidates.List, jsvalue.Str(raw))
		}
		accepted := migrationEUIs(candidates.List, current)
		if table != "gateway_locations" {
			old = migrationEUIs(append(old.List, accepted.List...), current)
		}
		sources.List = append(sources.List, jsvalue.Obj(p("source", jsvalue.Str(table)), p("accepted", accepted), p("rejected", bad)))
	}
	m.state.Set(p("gatewayMigrationCandidateSources", sources))
	m.state.Set(p("gatewayMigrationRejectedCandidates", rejected))
	m.state.Set(p("gatewayMigrationPaused", jsvalue.Bool(len(old.List) > 0)))
	if len(old.List) == 0 {
		m.state.Set(p("gatewayMigrationPendingBootstrap", jsvalue.Bool(false)))
		m.state.Set(p("gatewayMigrationPreviousGatewayDeviceEuis", old))
	}
	return old, nil
}

func (m *forcePreparation) recordMigration(old jsvalue.Value, current, at string, err error) {
	p := jsvalue.Property
	result := jsvalue.Obj(p("status", jsvalue.Str("migrated")), p("at", jsvalue.Str(at)), p("reason", jsvalue.Str("canonical_gateway_changed")), p("from", old), p("to", jsvalue.Str(current)), p("trigger", jsvalue.Str(m.trigger)), p("candidateSources", m.state.Get("gatewayMigrationCandidateSources")), p("rejectedCandidates", m.state.Get("gatewayMigrationRejectedCandidates")))
	if err != nil {
		result.Set(p("status", jsvalue.Str("failed")))
		result.Set(p("error", jsvalue.Str(err.Error())))
	} else {
		m.migrated = true
		m.state.Set(p("gatewayMigrationPendingBootstrap", jsvalue.Bool(true)))
		m.state.Set(p("gatewayMigrationPreviousGatewayDeviceEuis", old))
		m.state.Set(p("gatewayMigrationLastFrom", jsvalue.Str(strings.Join(migrationStrings(old), ","))))
	}
	m.state.Set(p("gatewayMigrationLastTo", jsvalue.Str(current)))
	m.state.Set(p("gatewayMigrationLastResult", result))
}

func migrationStrings(old jsvalue.Value) []string {
	list := make([]string, len(old.List))
	for i, v := range old.List {
		list[i] = v.MustString()
	}
	return list
}
