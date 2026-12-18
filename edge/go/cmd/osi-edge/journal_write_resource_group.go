package main

import (
	"bytes"
	"errors"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// jwrMemberIDs canonicalizes the submitted member list in its own order.
func jwrMemberIDs(members []jsvalue.Value) ([]string, error) {
	ids := make([]string, len(members))
	for i, member := range members {
		id, err := jwUUID(member, "members", true)
		if err != nil {
			return nil, err
		}
		ids[i] = id
	}
	return ids, nil
}

// jwrGroupMembers is validatedGroupMembers over sorted canonical ids.
func (j journalWrite) jwrGroupMembers(ids []string) error {
	if len(ids) > 100 {
		return jwError(413, "too_many_members", "A plot group may contain at most 100 plots")
	}
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		return jwError(422, "duplicate_member", "Plot group members must be unique")
	}
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, 0, len(ids)+2)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := j.rows("SELECT p.plot_uuid,s.layout_code FROM journal_plots AS p "+
		"JOIN journal_plot_settings AS s ON s.plot_uuid=p.plot_uuid "+
		"WHERE p.plot_uuid IN ("+journalPlaceholders(len(ids))+") "+
		"AND p.owner_user_uuid=? AND p.gateway_device_eui=? AND p.active=1 AND p.deleted_at IS NULL",
		append(args, j.p.owner.arg(), j.p.gateway)...)
	if err != nil {
		return err
	}
	if len(rows) != len(ids) {
		return jwError(404, "not_found", "One or more plots were not found")
	}
	for _, row := range rows[1:] {
		if !jwrSame(row.Get("layout_code"), rows[0].Get("layout_code")) {
			return jwError(422, "heterogeneous_group", "All plots in a group must use the same layout")
		}
	}
	return nil
}

// savePlotGroup is upsertPlotGroup. pathUUID is "" for a create.
func (j journalWrite) savePlotGroup(input jsvalue.Value, pathUUID string) (jsvalue.Value, error) {
	groupUUID, err := jwrResourceIDs(input, "group_uuid", pathUUID, "group")
	if err != nil {
		return jsvalue.Value{}, err
	}
	submitted := input.Get("members")
	if submitted.Kind == jsvalue.Array && len(submitted.List) > 0 {
		ids, err := jwrMemberIDs(submitted.List)
		if err != nil {
			return jsvalue.Value{}, err
		}
		caller := j
		if j, err = j.plotSetAccess(ids); err != nil {
			return jsvalue.Value{}, err
		}
		// A group belongs to the owner of its plots; a grant never lets another
		// account, admins included, create or rewrite it.
		if caller.scoped && j.p.owner.jsString() != caller.p.actor {
			return jsvalue.Value{}, jwError(403, "forbidden", "Only the owner of these plots may create or change their plot group")
		}
	}
	owner := j.p.owner.arg()
	existing, found, err := j.row("SELECT * FROM journal_plot_groups WHERE group_uuid=? AND owner_user_uuid=? "+
		"AND gateway_device_eui=? AND deleted_at IS NULL", groupUUID, owner, j.p.gateway)
	if err != nil {
		return jsvalue.Value{}, err
	}
	notFound := jwError(404, "not_found", "Plot group was not found")
	if pathUUID != "" && !found {
		return jsvalue.Value{}, notFound
	}
	if pathUUID == "" && !found {
		_, taken, err := j.row("SELECT 1 FROM journal_plot_groups WHERE group_uuid=?", groupUUID)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if taken {
			return jsvalue.Value{}, notFound
		}
	}
	creating := !found
	base := input.Get("base_sync_version")
	if err := jwrBaseVersion(base, creating); err != nil {
		return jsvalue.Value{}, err
	}
	if !creating && jwrVersion(existing) != base.Num {
		return jsvalue.Value{}, jwError(409, "stale_version", "Plot group version is stale")
	}
	label, err := jwrText(input.Get("label"), "label", true, 4096)
	if err != nil {
		return jsvalue.Value{}, err
	}
	flag := input.Get("resolved")
	if flag.Kind != jsvalue.Boolean {
		return jsvalue.Value{}, jwError(422, "invalid_resolved", "resolved must be a boolean")
	}
	resolved := flag.Bool

	stored := []jsvalue.Value{}
	if !creating {
		rows, err := j.rows("SELECT m.plot_uuid FROM journal_plot_group_members AS m "+
			"JOIN journal_plot_groups AS g ON g.group_uuid=m.group_uuid "+
			"JOIN journal_plots AS p ON p.plot_uuid=m.plot_uuid "+
			"WHERE m.group_uuid=? AND g.owner_user_uuid=? AND g.gateway_device_eui=? "+
			"AND p.owner_user_uuid=? AND p.gateway_device_eui=? ORDER BY m.plot_uuid",
			groupUUID, owner, j.p.gateway, owner, j.p.gateway)
		if err != nil {
			return jsvalue.Value{}, err
		}
		for _, row := range rows {
			stored = append(stored, row.Get("plot_uuid"))
		}
	}
	if submitted.Kind != jsvalue.Array {
		return jsvalue.Value{}, jwError(422, "invalid_members", "members must be an array")
	}
	requested, err := jwrMemberIDs(submitted.List)
	if err != nil {
		return jsvalue.Value{}, err
	}
	slices.Sort(requested)
	members := make([]jsvalue.Value, len(requested))
	for i, id := range requested {
		members[i] = jsvalue.Str(id)
	}
	before, err := jsvalue.Stringify(jsvalue.Arr(stored...))
	if err != nil {
		return jsvalue.Value{}, err
	}
	after, err := jsvalue.Stringify(jsvalue.Arr(members...))
	if err != nil {
		return jsvalue.Value{}, err
	}
	same := bytes.Equal(before, after)
	wasResolved := !creating && existing.Get("resolved_at").Truthy()
	if wasResolved && resolved && !same {
		return jsvalue.Value{}, jwError(409, "resolved_group_members_frozen", "Unresolve the plot group before changing membership")
	}
	// A resolved group keeps members that have since been archived.
	if wasResolved && resolved {
		members = stored
	} else if err := j.jwrGroupMembers(requested); err != nil {
		return jsvalue.Value{}, err
	}
	if !resolved && len(members) == 0 {
		return jsvalue.Value{}, jwError(422, "empty_active_group", "An unresolved plot group must contain at least one plot")
	}

	now := jsdate.ISOString(time.Now())
	var resolvedAt, resolver any
	if resolved {
		resolvedAt, resolver = now, j.p.actor
		if wasResolved {
			resolvedAt = jwrArg(existing.Get("resolved_at"))
		}
		if !creating && existing.Get("resolved_by_principal_uuid").Truthy() {
			resolver = jwrArg(existing.Get("resolved_by_principal_uuid"))
		}
	}
	nextVersion := int64(1)
	if creating {
		err = j.exec("INSERT INTO journal_plot_groups (group_uuid,label,gateway_device_eui,created_by_principal_uuid,"+
			"created_at,resolved_at,resolved_by_principal_uuid,sync_version,deleted_at,owner_user_uuid) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?)",
			groupUUID, jwrArg(label), j.p.gateway, j.p.actor, now, resolvedAt, resolver, nextVersion, nil, owner)
	} else {
		nextVersion = int64(jwrVersion(existing)) + 1
		err = j.exec("UPDATE journal_plot_groups SET label=?,resolved_at=?,resolved_by_principal_uuid=?,sync_version=? "+
			"WHERE group_uuid=? AND owner_user_uuid=? AND gateway_device_eui=? AND sync_version=?",
			jwrArg(label), resolvedAt, resolver, nextVersion, groupUUID, owner, j.p.gateway, jwrArg(existing.Get("sync_version")))
		if err == nil {
			err = j.exec("DELETE FROM journal_plot_group_members WHERE group_uuid=? "+
				"AND EXISTS (SELECT 1 FROM journal_plot_groups AS g WHERE g.group_uuid=? "+
				"AND g.owner_user_uuid=? AND g.gateway_device_eui=?)",
				groupUUID, groupUUID, owner, j.p.gateway)
		}
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	for _, member := range members {
		if err := j.exec("INSERT INTO journal_plot_group_members (group_uuid,plot_uuid) "+
			"SELECT g.group_uuid,p.plot_uuid FROM journal_plot_groups AS g,journal_plots AS p "+
			"WHERE g.group_uuid=? AND g.owner_user_uuid=? AND g.gateway_device_eui=? "+
			"AND g.deleted_at IS NULL AND p.plot_uuid=? AND p.owner_user_uuid=? "+
			"AND p.gateway_device_eui=? AND p.deleted_at IS NULL",
			groupUUID, owner, j.p.gateway, jwrArg(member), owner, j.p.gateway); err != nil {
			return jsvalue.Value{}, err
		}
	}

	row, written, err := j.row("SELECT * FROM journal_plot_groups WHERE group_uuid=? AND owner_user_uuid=? "+
		"AND gateway_device_eui=?", groupUUID, owner, j.p.gateway)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !written {
		return jsvalue.Value{}, errors.New("journal plot group was not stored")
	}
	aggregate := jwrGroupAggregate(row, members)
	emission, err := j.emitResource(aggregate, "JOURNAL_PLOT_GROUP", groupUUID, nextVersion, now, "JOURNAL_PLOT_GROUP_UPSERTED")
	if err != nil {
		return jsvalue.Value{}, err
	}
	// Plot groups have no V2 mutation, so this receipt has no mutation_uuid.
	return jsvalue.Obj(
		jsvalue.Property("plot_group", aggregate),
		jsvalue.Property("outbox_event_uuid", emission.Get("event_uuid")),
		jsvalue.Property("created", jsvalue.Bool(creating)),
	), nil
}

func jwrGroupAggregate(row jsvalue.Value, members []jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("contract_version", jsvalue.Num(1)),
		jsvalue.Property("group_uuid", row.Get("group_uuid")),
		jsvalue.Property("label", row.Get("label")),
		jsvalue.Property("owner_user_uuid", row.Get("owner_user_uuid")),
		jsvalue.Property("gateway_device_eui", row.Get("gateway_device_eui")),
		jsvalue.Property("created_by_principal_uuid", row.Get("created_by_principal_uuid")),
		jsvalue.Property("created_at", row.Get("created_at")),
		jsvalue.Property("resolved_at", row.Get("resolved_at")),
		jsvalue.Property("resolved_by_principal_uuid", row.Get("resolved_by_principal_uuid")),
		jsvalue.Property("sync_version", jsvalue.Num(jwrVersion(row))),
		jsvalue.Property("deleted_at", row.Get("deleted_at")),
		jsvalue.Property("members", jsvalue.Arr(members...)),
	)
}
