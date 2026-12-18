package main

// Port of the History API Router's four card preference branches at 86d3e16c:
// PUT .../cards/:cardId/preferences and POST .../cards/:cardId/opened for a
// zone or a gateway, with upsertPreference. Admission and card resolution are
// those of the card read routes. Only the caller's own
// history_card_preferences row is written. The router's read and write are
// separate statements; here they share one BEGIN IMMEDIATE transaction, so
// concurrent opens are all counted.

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("PUT", "/api/history/zones/:zoneId/cards/:cardId/preferences", (*backend).updateZoneHistoryCard, historyRouterCatch)
	registerWithCatch("POST", "/api/history/zones/:zoneId/cards/:cardId/opened", (*backend).openZoneHistoryCard, historyRouterCatch)
	registerWithCatch("PUT", "/api/history/gateways/:gatewayEui/cards/:cardId/preferences", (*backend).updateGatewayHistoryCard, historyRouterCatch)
	registerWithCatch("POST", "/api/history/gateways/:gatewayEui/cards/:cardId/opened", (*backend).openGatewayHistoryCard, historyRouterCatch)
}

var (
	historyZonePreferencesPath    = regexp.MustCompile(`^/api/history/zones/[^/]+/cards/[^/]+/preferences$`)
	historyZoneOpenedPath         = regexp.MustCompile(`^/api/history/zones/[^/]+/cards/[^/]+/opened$`)
	historyGatewayPreferencesPath = regexp.MustCompile(`^/api/history/gateways/[^/]+/cards/[^/]+/preferences$`)
	historyGatewayOpenedPath      = regexp.MustCompile(`^/api/history/gateways/[^/]+/cards/[^/]+/opened$`)
)

// historyPreferenceKey is the scope part of one preference row's identity.
// scope is zone or gateway; column and value name the zone or the gateway.
type historyPreferenceKey struct {
	scope, column string
	value         any
}

func (b *backend) updateZoneHistoryCard(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body) {
	b.zoneHistoryCardPreference(w, r, path, body, http.MethodPut, historyZonePreferencesPath, false)
}

func (b *backend) openZoneHistoryCard(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body) {
	b.zoneHistoryCardPreference(w, r, path, body, http.MethodPost, historyZoneOpenedPath, true)
}

func (b *backend) updateGatewayHistoryCard(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body) {
	b.gatewayHistoryCardPreference(w, r, path, body, http.MethodPut, historyGatewayPreferencesPath, false)
}

func (b *backend) openGatewayHistoryCard(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body) {
	b.gatewayHistoryCardPreference(w, r, path, body, http.MethodPost, historyGatewayOpenedPath, true)
}

func (b *backend) zoneHistoryCardPreference(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body,
	method string, pattern *regexp.Regexp, opened bool) {
	session, ok := b.historyCardsAdmit(w, r, method, pattern)
	if !ok {
		return
	}
	_, zone, cards, problem := b.historyZone(r.Context(), session, path["zoneId"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	key := historyPreferenceKey{"zone", "zone_id", zone["id"].arg()}
	b.respondHistoryCardPreference(w, r, session.UserID, key, cards, path["cardId"], body, opened)
}

func (b *backend) gatewayHistoryCardPreference(w http.ResponseWriter, r *http.Request, path params, body httpbody.Body,
	method string, pattern *regexp.Regexp, opened bool) {
	session, ok := b.historyCardsAdmit(w, r, method, pattern)
	if !ok {
		return
	}
	eui, _, cards, problem := b.historyGateway(r.Context(), session, path["gatewayEui"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	key := historyPreferenceKey{"gateway", "gateway_eui", eui}
	b.respondHistoryCardPreference(w, r, session.UserID, key, cards, path["cardId"], body, opened)
}

// respondHistoryCardPreference is findCard and upsertPreference.
func (b *backend) respondHistoryCardPreference(w http.ResponseWriter, r *http.Request, userID float64,
	key historyPreferenceKey, cards []historyCard, rawID string, body httpbody.Body, opened bool) {
	card, found := findHistoryCard(cards, rawID)
	if !found {
		historyError(w, 404, "History card not found")
		return
	}
	changes, err := historyPreferenceChanges(body.Value)
	var row analysisChannelsRow
	if err == nil {
		row, err = b.upsertHistoryPreference(r.Context(), userID, key, card.id, changes, opened)
	}
	var thrown *jsvalue.JSError
	switch {
	case errors.As(err, &thrown):
		historyError(w, 500, thrown.Message)
		return
	case err != nil:
		historyError(w, 500, zoneDBMessage(err))
		return
	}

	order := jsvalue.Nil()
	if value := row["manual_order"]; value.notNull() {
		order = jsvalue.Num(value.number())
	}
	count := 0.0
	if value := row["open_count"]; value.truthy() {
		count = value.number()
	}
	view := row["last_view_mode"].orNull()
	if row["last_view_mode"].is("advanced") {
		view = jsvalue.Nil()
	}
	flag := func(column string) jsvalue.Value {
		return jsvalue.Bool(historyColumn{value: row[column], present: true}.isDefault())
	}
	respond(w, 200,
		jsvalue.Property("cardId", row["card_id"].json()),
		jsvalue.Property("scope", row["scope_type"].json()),
		jsvalue.Property("pinned", flag("pinned")),
		jsvalue.Property("manualOrder", order),
		jsvalue.Property("openCount", jsvalue.Num(count)),
		jsvalue.Property("lastOpenedAt", row["last_opened_at"].orNull()),
		jsvalue.Property("lastViewMode", view),
		jsvalue.Property("hidden", flag("hidden")),
		jsvalue.Property("updatedAt", row["updated_at"].json()),
	)
}

// historyPreferenceChanges is the columns a body sets, by column name. An
// absent field keeps the stored value, and a camelCase name wins over its
// snake_case alias. A body that is not an object sets nothing.
func historyPreferenceChanges(body jsvalue.Value) (changes map[string]any, err error) {
	defer jsvalue.CatchConversion(&err)
	changes = map[string]any{}
	field := func(names ...string) (jsvalue.Value, bool) {
		for _, name := range names {
			if value := body.Get(name); value.Kind != jsvalue.Undefined {
				return value, true
			}
		}
		return jsvalue.Value{}, false
	}
	for _, column := range []string{"pinned", "hidden"} {
		if value, ok := field(column); ok {
			// boolValue: true, 1, "1" and "true" set the flag.
			set := value.Kind == jsvalue.Boolean && value.Bool ||
				value.Kind == jsvalue.Number && value.Num == 1 ||
				value.Kind == jsvalue.String && (value.MustString() == "1" || value.MustString() == "true")
			changes[column] = 0
			if set {
				changes[column] = 1
			}
		}
	}
	if value, ok := field("manualOrder", "manual_order"); ok {
		changes["manual_order"] = nil
		if value.Kind != jsvalue.Null {
			// A value that is not a number binds NaN, which SQLite stores as NULL.
			changes["manual_order"] = value.MustNumber()
		}
	}
	if value, ok := field("lastViewMode", "last_view_mode"); ok {
		changes["last_view_mode"] = nil
		if text := jsvalue.Trim(value.OrEmpty().MustString()); text != "" {
			changes["last_view_mode"] = text
		}
	}
	return changes, nil
}

// upsertHistoryPreference applies changes to the caller's row for one card,
// counting an open when opened is set, and returns the stored row. A stored
// or requested "advanced" view leaves the stored view as it is.
func (b *backend) upsertHistoryPreference(ctx context.Context, userID float64, key historyPreferenceKey,
	cardID string, changes map[string]any, opened bool) (row analysisChannelsRow, err error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	where := "user_id = ? AND scope_type = '" + key.scope + "' AND " + key.column + " = ? AND card_id = ?"
	identity := []any{userID, key.value, cardID}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		read := func() ([]analysisChannelsRow, error) {
			return analysisChannelsRows(ctx, tx, "SELECT * FROM history_card_preferences WHERE "+where+" LIMIT 1", identity...)
		}
		stored, err := read()
		if err != nil {
			return err
		}
		users, err := analysisChannelsRows(ctx, tx, "SELECT user_uuid FROM users WHERE id = ? LIMIT 1", userID)
		if err != nil {
			return err
		}
		var owner any
		if len(users) > 0 && users[0]["user_uuid"].truthy() {
			owner = users[0]["user_uuid"].bindJS()
		}

		var existing analysisChannelsRow
		if len(stored) > 0 {
			existing = stored[0]
		}
		// number is Number(existing.column || 0); a new row has no columns.
		number := func(column string) float64 {
			if value := existing[column]; value.truthy() {
				return value.number()
			}
			return 0
		}
		pick := func(column string, kept any) any {
			if value, ok := changes[column]; ok {
				return value
			}
			return kept
		}
		now := jsdate.ISOString(time.Now())
		view := existing["last_view_mode"].bindJS()
		if requested := pick("last_view_mode", view); !existing["last_view_mode"].is("advanced") && requested != "advanced" {
			view = requested
		}
		count, lastOpened := number("open_count"), existing["last_opened_at"].bindJS()
		if opened {
			count, lastOpened = count+1, now
		}
		values := []any{owner, pick("pinned", number("pinned")), pick("manual_order", existing["manual_order"].bindJS()),
			count, lastOpened, view, pick("hidden", number("hidden")), now}

		if existing != nil {
			_, err = tx.ExecContext(ctx, "UPDATE history_card_preferences SET owner_user_uuid = ?, pinned = ?, manual_order = ?, "+
				"open_count = ?, last_opened_at = ?, last_view_mode = ?, hidden = ?, updated_at = ? WHERE "+where,
				append(values, identity...)...)
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO history_card_preferences(owner_user_uuid, pinned, manual_order, open_count, "+
				"last_opened_at, last_view_mode, hidden, updated_at, user_id, scope_type, "+key.column+", card_id) "+
				"VALUES(?,?,?,?,?,?,?,?,?,'"+key.scope+"',?,?)", append(values, identity...)...)
		}
		if err != nil {
			return err
		}
		refreshed, err := read()
		if err != nil {
			return err
		}
		if len(refreshed) == 0 {
			return errors.New("history card preference was not stored")
		}
		row = refreshed[0]
		return nil
	})
	return row, err
}
