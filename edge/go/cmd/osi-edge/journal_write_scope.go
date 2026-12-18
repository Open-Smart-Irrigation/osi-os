package main

import "osi-edge/internal/jsvalue"

// Resolve permissions inside the same transaction as the mutation. The
// effective owner can change on delegated writes, but the actor never does.
func (j journalWrite) freshScope() (userScope, error) {
	scope, err := loadUserScope(j.ctx, j.tx, storedOf(j.p.actor))
	if err != nil {
		return scope, journalScopeFailure(err)
	}
	if scope.disabled {
		return scope, jwError(403, "internal_error", "account disabled")
	}
	return scope, nil
}

func (j journalWrite) checkRole() error {
	if !j.scoped {
		return nil
	}
	scope, err := j.freshScope()
	if err != nil {
		return err
	}
	if !scopeCanMutate(scope.roleValue) {
		return jwError(403, "forbidden", "Viewers cannot modify journal data")
	}
	return nil
}

func (j journalWrite) farmWideWritable() (bool, error) {
	if !j.scoped {
		return true, nil
	}
	scope, err := j.freshScope()
	if err != nil {
		return false, err
	}
	if scope.roleValue.is("admin") {
		return true, nil
	}
	if !scopeCanMutate(scope.roleValue) {
		return false, nil
	}
	row, ok, err := j.row(`SELECT user_uuid,disabled_at FROM users WHERE server_url IS NOT NULL AND server_url <> ''
 ORDER BY server_linked_at DESC,id DESC LIMIT 1`)
	if err != nil || !ok {
		return false, err
	}
	return row.Get("disabled_at").Kind == jsvalue.Null && row.Get("user_uuid").MustString() == j.p.actor, nil
}

func (j journalWrite) zoneAccess(uuid string) (journalWrite, error) {
	if !j.scoped {
		return j, nil
	}
	scope, err := j.freshScope()
	if err != nil {
		return j, err
	}
	if uuid == "" || !scopeKeyHas(scope.zoneKeys, storedOf(uuid)) {
		return j, jwError(404, "internal_error", "zone not found")
	}
	row, ok, err := j.row(`SELECT z.user_id,u.user_uuid AS owner_user_uuid FROM irrigation_zones z
 JOIN users u ON u.id=z.user_id WHERE z.zone_uuid=? AND z.deleted_at IS NULL LIMIT 1`, uuid)
	if err != nil {
		return j, err
	}
	if !ok {
		return j, jwError(404, "not_found", "Zone was not found")
	}
	return j.forOwner(row), nil
}

func (j journalWrite) forOwner(row jsvalue.Value) journalWrite {
	j.p.owner = storedOf(row.Get("owner_user_uuid").MustString())
	j.p.userID = row.Get("user_id").Num
	return j
}

func (j journalWrite) plotAccess(uuid string) (journalWrite, error) {
	if !j.scoped {
		return j, nil
	}
	scope, err := j.freshScope()
	if err != nil {
		return j, err
	}
	for _, plot := range scope.plots.List {
		if plot.Kind != jsvalue.String || plot.MustString() != uuid {
			continue
		}
		row, ok, err := j.row(`SELECT p.owner_user_uuid,u.id AS user_id FROM journal_plots p
 JOIN users u ON u.user_uuid=p.owner_user_uuid
 WHERE p.plot_uuid=? AND p.gateway_device_eui=? AND p.deleted_at IS NULL LIMIT 1`, uuid, j.p.gateway)
		if err != nil {
			return j, err
		}
		if !ok {
			return j, jwError(404, "not_found", "Plot was not found")
		}
		return j.forOwner(row), nil
	}
	return j, jwError(404, "internal_error", "plot not found")
}

func (j journalWrite) plotSetAccess(ids []string) (journalWrite, error) {
	if !j.scoped {
		return j, nil
	}
	seen := map[string]bool{}
	effective := j
	for _, id := range ids {
		if seen[id] {
			continue
		}
		candidate, err := j.plotAccess(id)
		if err != nil {
			return j, err
		}
		if len(seen) > 0 && candidate.p.owner.jsString() != effective.p.owner.jsString() {
			return j, jwError(422, "mixed_plot_owners", "A journal write cannot span plots with different owners")
		}
		seen[id] = true
		effective = candidate
	}
	return effective, nil
}

func (j journalWrite) entryAccess(uuid string) (journalWrite, error) {
	if !j.scoped {
		return j, nil
	}
	entry, ok, err := j.row(`SELECT plot_uuid,zone_id,zone_uuid,owner_user_uuid,user_id,status FROM journal_entries
 WHERE entry_uuid=? AND gateway_device_eui=? AND deleted_at IS NULL LIMIT 1`, uuid, j.p.gateway)
	missing := jwError(404, "not_found", "Journal entry was not found")
	if err != nil {
		return j, err
	}
	if !ok {
		return j, missing
	}
	if plot := entry.Get("plot_uuid"); plot.Truthy() {
		return j.plotAccess(plot.MustString())
	}
	zone, id := entry.Get("zone_uuid"), entry.Get("zone_id")
	if zone.Kind == jsvalue.Null && id.Kind == jsvalue.Null {
		var allowed bool
		if entry.Get("status").MustString() == "draft" {
			scope, err := j.freshScope()
			if err != nil {
				return j, err
			}
			allowed = scope.roleValue.is("admin") || entry.Get("owner_user_uuid").MustString() == j.p.actor
		} else {
			allowed, err = j.farmWideWritable()
			if err != nil {
				return j, err
			}
		}
		if !allowed {
			return j, missing
		}
	} else {
		if zone.Kind == jsvalue.Null {
			row, _, err := j.row("SELECT zone_uuid FROM irrigation_zones WHERE id=? LIMIT 1", id.Num)
			if err != nil {
				return j, err
			}
			zone = row.Get("zone_uuid")
		}
		if _, err := j.zoneAccess(zone.OrEmpty().MustString()); err != nil {
			return j, err
		}
	}
	return j.forOwner(entry), nil
}
