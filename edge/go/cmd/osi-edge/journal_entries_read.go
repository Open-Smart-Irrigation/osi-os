package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const journalEntriesPath = "/api/journal/entries"

func init() {
	registerWithCatch("GET", "/api/journal/entries", (*backend).getJournalEntries, journalReadCatch)
}

func (b *backend) getJournalEntries(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalEntries(w, r, false)
}

func (b *backend) serveJournalEntries(w http.ResponseWriter, r *http.Request, userSurface bool) {
	ctx := r.Context()
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != journalEntriesPath {
		sendJournalNotFound(w)
		return
	}

	query := httpbody.ParseQuery(r.URL.RawQuery)
	var page jsvalue.Value
	err := b.db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		selection, err := parseJournalEntrySelection(query)
		if err != nil {
			return err
		}
		page, err = b.listJournalEntries(ctx, q, principal, scopedAccess(), selection)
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
	sendJournalJSON(w, 200, page)
}

func (b *backend) listJournalEntries(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool, sel journalEntrySelection) (jsvalue.Value, error) {
	where, args, err := b.journalEntryWhere(ctx, q, p, scoped, sel)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if sel.cursor != nil {
		where += " AND (e.occurred_start<? OR (e.occurred_start=? AND e.entry_uuid>?))"
		args = append(args, sel.cursor.start, sel.cursor.start, sel.cursor.id)
	}
	args = append(args, sel.limit+1)
	rows, err := queryZones(ctx, q, "SELECT e.* FROM journal_entries AS e WHERE "+where+
		" ORDER BY e.occurred_start DESC,e.entry_uuid ASC LIMIT ?", args...)
	if err != nil {
		return jsvalue.Value{}, err
	}
	more := len(rows) > sel.limit
	if more {
		rows = rows[:sel.limit]
	}
	entries, err := projectJournalEntryPage(ctx, q, rows)
	if err != nil {
		return jsvalue.Value{}, err
	}
	next := jsvalue.Nil()
	if more {
		next, err = sel.nextCursor(rows[len(rows)-1])
		if err != nil {
			return jsvalue.Value{}, err
		}
	}
	return jsvalue.Obj(jsvalue.Property("entries", jsvalue.Arr(entries...)),
		jsvalue.Property("next_cursor", next)), nil
}

// journalEntryWhere shares the authorized row selection between entries and CSV.
func (b *backend) journalEntryWhere(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool, sel journalEntrySelection) (string, []any, error) {
	if scoped {
		scope, err := b.resolveScopeWithInvalidationRetry(ctx, q, storedOf(p.actor))
		if err != nil {
			return "", nil, journalScopeFailure(err)
		}
		if scope.disabled {
			return "", nil, &journalReadProblem{403, "forbidden", "Account is disabled"}
		}
	}
	where := "e.gateway_device_eui=? AND e.deleted_at IS NULL"
	args := []any{p.gateway}
	if !scoped {
		where = "e.owner_user_uuid=? AND e.user_id=? AND " + where
		args = []any{p.owner.arg(), p.userID, p.gateway}
	}
	clause, plotArgs, err := resolveJournalEntryPlots(ctx, q, p, scoped, sel)
	if err != nil {
		return "", nil, err
	}
	where += clause
	args = append(args, plotArgs...)
	if status := sel.filters["status"]; status != "all" {
		where += " AND e.status=?"
		args = append(args, status)
	}
	if zone := sel.filters["zone_uuid"]; zone != "" {
		zoneID, err := resolveJournalEntryZone(ctx, q, p, scoped, zone)
		if err != nil {
			return "", nil, err
		}
		where += " AND e.zone_id=?"
		args = append(args, zoneID)
	}
	for _, field := range []string{"entry_uuid", "activity_code", "campaign_uuid", "protocol_code",
		"protocol_version", "observation_unit_code", "batch_uuid", "pass_uuid"} {
		if value := sel.filters[field]; value != "" {
			where += " AND e." + field + "=?"
			args = append(args, value)
		}
	}
	if sel.from != "" {
		where += " AND e.occurred_start>=?"
		args = append(args, sel.from)
	}
	if sel.to != "" {
		where += " AND e.occurred_start<=?"
		args = append(args, sel.to)
	}
	return where, args, nil
}

var journalScopeNotFound = &journalReadProblem{404, "scope_not_found", "Journal scope was not found"}

func resolveJournalEntryPlots(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool, sel journalEntrySelection) (string, []any, error) {
	filter := sel.filters
	sourceArgs := func(value string) []any {
		args := []any{value, p.gateway}
		if !scoped {
			args = append(args, p.owner.arg())
		}
		return args
	}
	owner := ""
	if !scoped {
		owner = " AND owner_user_uuid=?"
	}
	if id := filter["plot_uuid"]; id != "" {
		var key storedValue
		err := q.QueryRowContext(ctx, "SELECT plot_uuid FROM journal_plots WHERE plot_uuid=? AND gateway_device_eui=?"+
			owner+" LIMIT 1", sourceArgs(id)...).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			err = journalScopeNotFound
		}
		return " AND e.plot_uuid=?", []any{key.arg()}, err
	}

	var query string
	var args []any
	if station := filter["station_code"]; station != "" {
		query = "SELECT plot_uuid FROM journal_plots WHERE station_code=? AND gateway_device_eui=? AND deleted_at IS NULL" +
			owner + " ORDER BY plot_uuid"
		args = sourceArgs(station)
	} else if id := filter["group_uuid"]; id != "" {
		var group storedValue
		err := q.QueryRowContext(ctx, "SELECT group_uuid FROM journal_plot_groups WHERE group_uuid=? AND gateway_device_eui=? AND deleted_at IS NULL"+
			owner+" LIMIT 1", sourceArgs(id)...).Scan(&group)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, journalScopeNotFound
		}
		if err != nil {
			return "", nil, err
		}
		query = "SELECT p.plot_uuid FROM journal_plot_group_members AS m JOIN journal_plots AS p ON p.plot_uuid=m.plot_uuid " +
			"WHERE m.group_uuid=? AND p.gateway_device_eui=? AND p.deleted_at IS NULL"
		args = []any{group.arg(), p.gateway}
		if !scoped {
			query += " AND p.owner_user_uuid=?"
			args = append(args, p.owner.arg())
		}
		query += " ORDER BY p.plot_uuid"
	} else {
		return "", nil, nil
	}
	rows, err := queryZones(ctx, q, query, args...)
	if err != nil {
		return "", nil, err
	}
	if len(rows) == 0 {
		return "", nil, journalScopeNotFound
	}
	keys := make([]any, len(rows))
	for i, row := range rows {
		keys[i] = storedOfJS(row.Get("plot_uuid")).arg()
	}
	return " AND e.plot_uuid IN (" + journalPlaceholders(len(keys)) + ")", keys, nil
}

func resolveJournalEntryZone(ctx context.Context, q farmReadQueries, p journalReadPrincipal, scoped bool, zone string) (float64, error) {
	query := "SELECT z.id FROM irrigation_zones AS z WHERE z.zone_uuid=? AND z.deleted_at IS NULL" +
		" AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL)"
	args := []any{zone, p.gateway}
	if !scoped {
		query = "SELECT z.id FROM irrigation_zones AS z JOIN users AS u ON u.id=z.user_id" +
			" WHERE z.zone_uuid=? AND z.user_id=? AND u.user_uuid=? AND z.deleted_at IS NULL" +
			" AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL)"
		args = []any{zone, p.userID, p.owner.arg(), p.gateway}
	}
	var id float64
	err := q.QueryRowContext(ctx, query+" LIMIT 1", args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = &journalReadProblem{404, "not_found", "Zone was not found"}
	}
	return id, err
}

func journalPlaceholders(count int) string {
	return strings.Repeat("?,", count-1) + "?"
}

func journalEntryLocalDate(row jsvalue.Value) (string, error) {
	at, ok := jsdate.Parse(row.Get("occurred_start").MustString(), nil)
	offset, err := row.Get("occurred_utc_offset_minutes").CoerceNumber()
	if !ok || err != nil {
		return "", errors.New("invalid Journal local date")
	}
	local, valid := jsdate.FromMilliseconds(float64(at.UnixMilli()) + offset*60000)
	if !valid {
		return "", errors.New("invalid Journal local date")
	}
	return jsdate.ISOString(local)[:10], nil
}
