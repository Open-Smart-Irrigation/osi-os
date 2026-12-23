package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/journal/plot-groups", (*backend).getJournalPlotGroups, journalReadCatch)
}

func (b *backend) getJournalPlotGroups(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalPlotGroups(w, r, false)
}

func (b *backend) serveJournalPlotGroups(w http.ResponseWriter, r *http.Request, userSurface bool) {
	ctx := r.Context()
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/journal/plot-groups" {
		sendJournalNotFound(w)
		return
	}
	var body jsvalue.Value
	err := b.db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		var err error
		body, err = b.listJournalPlotGroups(ctx, q, principal, scopedAccess())
		return err
	})
	if err != nil {
		var problem *journalReadProblem
		if errors.As(err, &problem) {
			sendJournalProblem(w, *problem)
		} else {
			sendJournalProblem(w, journalReadError)
		}
		return
	}
	sendJournalJSON(w, 200, body)
}

func (b *backend) listJournalPlotGroups(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool) (jsvalue.Value, error) {
	if scoped {
		scope, err := b.resolveScopeWithInvalidationRetry(ctx, q, storedOf(p.actor))
		if err != nil {
			return jsvalue.Value{}, journalScopeFailure(err)
		}
		if scope.disabled {
			return jsvalue.Value{}, &journalReadProblem{403, "forbidden", "Account is disabled"}
		}
	}

	selection := "SELECT * FROM journal_plot_groups WHERE gateway_device_eui=? AND deleted_at IS NULL"
	args := []any{p.gateway}
	if !scoped {
		selection += " AND owner_user_uuid=?"
		args = append(args, p.owner.arg())
	}
	rows, err := queryZones(ctx, q, selection+" ORDER BY resolved_at IS NOT NULL,label,group_uuid", args...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if len(rows) == 0 {
		return jsvalue.Obj(jsvalue.Property("plot_groups", jsvalue.Arr())), nil
	}

	args = make([]any, 0, len(rows)+4)
	for _, row := range rows {
		args = append(args, storedOfJS(row.Get("group_uuid")).arg())
	}
	selection = "SELECT m.group_uuid,m.plot_uuid FROM journal_plot_group_members AS m " +
		"JOIN journal_plot_groups AS g ON g.group_uuid=m.group_uuid " +
		"JOIN journal_plots AS p ON p.plot_uuid=m.plot_uuid " +
		"WHERE m.group_uuid IN (" + journalPlaceholders(len(rows)) + ")"
	if scoped {
		selection += " AND g.gateway_device_eui=? AND g.deleted_at IS NULL" +
			" AND p.gateway_device_eui=? AND p.deleted_at IS NULL"
		args = append(args, p.gateway, p.gateway)
	} else {
		// The legacy contract retains a group's archived plots.
		selection += " AND g.owner_user_uuid=? AND g.gateway_device_eui=?" +
			" AND p.owner_user_uuid=? AND p.gateway_device_eui=?"
		args = append(args, p.owner.arg(), p.gateway, p.owner.arg(), p.gateway)
	}
	memberships, err := queryZones(ctx, q, selection+" ORDER BY m.group_uuid,m.plot_uuid", args...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	byGroup := make(map[string][]jsvalue.Value, len(rows))
	for _, member := range memberships {
		if key, ok := storedOfJS(member.Get("group_uuid")).key(); ok {
			byGroup[key] = append(byGroup[key], member.Get("plot_uuid"))
		}
	}

	groups := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		key, _ := storedOfJS(row.Get("group_uuid")).key()
		members := byGroup[key]
		slices.SortStableFunc(members, func(a, b jsvalue.Value) int {
			return slices.Compare(jsvalue.Str(storedOfJS(a).jsString()).Text, jsvalue.Str(storedOfJS(b).jsString()).Text)
		})
		groups[i] = jsvalue.Obj(
			jsvalue.Property("contract_version", jsvalue.Num(1)),
			jsvalue.Property("group_uuid", row.Get("group_uuid")),
			jsvalue.Property("label", row.Get("label")),
			jsvalue.Property("owner_user_uuid", row.Get("owner_user_uuid")),
			jsvalue.Property("gateway_device_eui", row.Get("gateway_device_eui")),
			jsvalue.Property("created_by_principal_uuid", row.Get("created_by_principal_uuid")),
			jsvalue.Property("created_at", row.Get("created_at")),
			jsvalue.Property("resolved_at", storedOfJS(row.Get("resolved_at")).json()),
			jsvalue.Property("resolved_by_principal_uuid", storedOfJS(row.Get("resolved_by_principal_uuid")).json()),
			jsvalue.Property("sync_version", jsvalue.Num(storedOfJS(row.Get("sync_version")).number())),
			jsvalue.Property("deleted_at", storedOfJS(row.Get("deleted_at")).json()),
			jsvalue.Property("members", jsvalue.Arr(members...)),
		)
	}
	return jsvalue.Obj(jsvalue.Property("plot_groups", jsvalue.Arr(groups...))), nil
}
