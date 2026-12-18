package main

import (
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const jwrPlotSelect = "SELECT p.*,s.layout_code,s.context_json,s.updated_at AS settings_updated_at," +
	"s.updated_by_principal_uuid,s.sync_version AS settings_sync_version " +
	"FROM journal_plots AS p JOIN journal_plot_settings AS s ON s.plot_uuid=p.plot_uuid " +
	"WHERE p.plot_uuid=? AND p.owner_user_uuid=? AND p.gateway_device_eui=?"

// jwrPlotDTO is the plot as the GUI receives it, with the open crop cycles and
// the weather source read inside the write transaction.
func (j journalWrite) jwrPlotDTO(plotUUID string) (jsvalue.Value, error) {
	row, found, err := j.row(jwrPlotSelect, plotUUID, j.p.owner.arg(), j.p.gateway)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, errors.New("journal plot or its settings are missing")
	}
	crops, err := journalPlotActiveCrops(j.ctx, j.tx, storedOfJS(row.Get("plot_uuid")), journalPlotDay(time.Now()))
	if err != nil {
		return jsvalue.Value{}, err
	}
	weather, err := journalPlotHasWeather(j.ctx, j.tx, storedOfJS(row.Get("zone_uuid")), j.p, j.scoped)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return journalPlotDTO(row, crops, weather), nil
}

// jwrOwnedZone is ownedZone. In scoped mode the zone check uses the zone's own
// owner; the caller's effective principal is not changed.
func (j journalWrite) jwrOwnedZone(zoneUUID string) (jsvalue.Value, error) {
	const selection = "SELECT z.id,z.name,z.zone_uuid,z.gateway_device_eui,z.user_id,u.user_uuid " +
		"FROM irrigation_zones AS z JOIN users AS u ON u.id=z.user_id "
	var row jsvalue.Value
	var found bool
	var err error
	if j.scoped {
		access, accessErr := j.zoneAccess(zoneUUID)
		if accessErr != nil {
			return jsvalue.Value{}, accessErr
		}
		row, found, err = j.row(selection+"WHERE z.zone_uuid=? AND z.deleted_at IS NULL "+
			"AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL) LIMIT 1", zoneUUID, access.p.gateway)
	} else {
		row, found, err = j.row(selection+"WHERE z.zone_uuid=? AND z.user_id=? AND u.user_uuid=? AND z.deleted_at IS NULL "+
			"AND (z.gateway_device_eui=? OR z.gateway_device_eui IS NULL) LIMIT 1",
			zoneUUID, j.p.userID, j.p.owner.arg(), j.p.gateway)
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, jwError(404, "not_found", "Zone was not found")
	}
	return row, nil
}

// jwrLayout is activeLayout. version is nil when the request names none.
func (j journalWrite) jwrLayout(code jsvalue.Value, version *float64) (jsvalue.Value, error) {
	normalized, err := jwrText(code, "layout_code", true, 120)
	if err != nil {
		return jsvalue.Value{}, err
	}
	var row jsvalue.Value
	var found bool
	if version == nil {
		row, found, err = j.row("SELECT code,version FROM journal_layouts WHERE code=? AND active=1 ORDER BY version DESC LIMIT 1",
			jwrArg(normalized))
	} else {
		if !jwrInteger(*version) || *version < 1 {
			return jsvalue.Value{}, jwError(422, "invalid_layout", "layout_version is invalid")
		}
		row, found, err = j.row("SELECT code,version FROM journal_layouts WHERE code=? AND version=? AND active=1",
			jwrArg(normalized), *version)
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !found {
		return jsvalue.Value{}, jwError(422, "invalid_layout", "Layout version is not active")
	}
	return row, nil
}

// jwrContextJSON is validatedContextJson: the submitted string is stored as is.
func jwrContextJSON(value jsvalue.Value) (any, error) {
	if jwrAbsent(value) {
		return nil, nil
	}
	field := jwrField("context_json")
	if value.Kind != jsvalue.String {
		return nil, jwError(422, "invalid_type", "context_json must be a JSON string", field)
	}
	text := value.UTF8(false)
	if len(text) > 64*1024 {
		return nil, jwError(422, "limit_exceeded", "context_json exceeds the 64 KiB limit", field)
	}
	parsed, err := jsvalue.Parse(text)
	if err != nil {
		return nil, jwError(422, "invalid_json", "context_json must contain valid JSON", field)
	}
	if parsed.Kind != jsvalue.Object {
		return nil, jwError(422, "invalid_type", "context_json must be a JSON object", field)
	}
	return string(text), nil
}

// savePlot is upsertPlot. pathUUID is "" for a create. With returnExisting a
// create for a zone that already has an active plot answers that plot.
func (j journalWrite) savePlot(input jsvalue.Value, pathUUID string, returnExisting bool) (jsvalue.Value, error) {
	plotUUID, err := jwrResourceIDs(input, "plot_uuid", pathUUID, "plot")
	if err != nil {
		return jsvalue.Value{}, err
	}
	if pathUUID != "" {
		if j, err = j.plotAccess(plotUUID); err != nil {
			return jsvalue.Value{}, err
		}
	}
	zoneUUID, err := jwUUID(input.Get("zone_uuid"), "zone_uuid", false)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if pathUUID == "" && zoneUUID != "" {
		if j, err = j.zoneAccess(zoneUUID); err != nil {
			return jsvalue.Value{}, err
		}
	}

	existing, found, err := j.row("SELECT * FROM journal_plots WHERE plot_uuid=? AND owner_user_uuid=? "+
		"AND gateway_device_eui=? AND deleted_at IS NULL", plotUUID, j.p.owner.arg(), j.p.gateway)
	if err != nil {
		return jsvalue.Value{}, err
	}
	notFound := jwError(404, "not_found", "Plot was not found")
	if pathUUID != "" && !found {
		return jsvalue.Value{}, notFound
	}
	if pathUUID == "" && !found {
		_, taken, err := j.row("SELECT 1 FROM journal_plots WHERE plot_uuid=?", plotUUID)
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

	var zoneArg any
	if zoneUUID != "" {
		zoneArg = zoneUUID
		if _, err := j.jwrOwnedZone(zoneUUID); err != nil {
			return jsvalue.Value{}, err
		}
		other, taken, err := j.row("SELECT plot_uuid FROM journal_plots WHERE owner_user_uuid=? AND gateway_device_eui=? "+
			"AND zone_uuid=? AND active=1 AND deleted_at IS NULL AND plot_uuid<>? ORDER BY created_at,plot_uuid LIMIT 1",
			j.p.owner.arg(), j.p.gateway, zoneUUID, plotUUID)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if taken {
			if !creating || !returnExisting {
				return jsvalue.Value{}, jwError(409, "zone_plot_conflict", "This zone already has an active application plot")
			}
			plot, err := j.jwrPlotDTO(storedOfJS(other.Get("plot_uuid")).jsString())
			if err != nil {
				return jsvalue.Value{}, err
			}
			return jsvalue.Obj(jsvalue.Property("plot", plot), jsvalue.Property("created", jsvalue.Bool(false))), nil
		}
	}

	var version *float64
	if raw := input.Get("layout_version"); !jwrAbsent(raw) {
		n, err := raw.CoerceNumber()
		if err != nil {
			return jsvalue.Value{}, err
		}
		version = &n
	}
	layout, err := j.jwrLayout(input.Get("layout_code"), version)
	if err != nil {
		return jsvalue.Value{}, err
	}
	contextJSON, err := jwrContextJSON(input.Get("context_json"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !creating {
		if jwrVersion(existing) != base.Num {
			return jsvalue.Value{}, jwError(409, "stale_version", "Plot version is stale")
		}
		settings, haveSettings, err := j.row("SELECT * FROM journal_plot_settings WHERE plot_uuid=?", plotUUID)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if haveSettings && !jwrSame(settings.Get("layout_code"), layout.Get("code")) {
			mixed, err := j.jwrGroupWouldMixLayouts(plotUUID, jwrArg(layout.Get("code")))
			if err != nil {
				return jsvalue.Value{}, err
			}
			if mixed {
				return jsvalue.Value{}, jwError(409, "heterogeneous_group",
					"Layout change would make an unresolved plot group heterogeneous")
			}
		}
	}

	plotCode, err := jwrText(input.Get("plot_code"), "plot_code", true, 240)
	if err != nil {
		return jsvalue.Value{}, err
	}
	name, err := jwrText(input.Get("name"), "name", false, 4096)
	if err != nil {
		return jsvalue.Value{}, err
	}
	station, err := jwrText(input.Get("station_code"), "station_code", false, 240)
	if err != nil {
		return jsvalue.Value{}, err
	}
	cropHint, err := jwrText(input.Get("crop_hint"), "crop_hint", false, 4096)
	if err != nil {
		return jsvalue.Value{}, err
	}
	var area any
	if raw := input.Get("area_m2"); !jwrAbsent(raw) {
		n, err := raw.CoerceNumber()
		if err != nil {
			return jsvalue.Value{}, err
		}
		if math.IsInf(n, 0) || !(n > 0) {
			return jsvalue.Value{}, jwError(422, "invalid_area", "area_m2 must be a positive finite number")
		}
		area = n
	}
	active, valid, err := jwrFlag(input.Get("active"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !valid {
		return jsvalue.Value{}, jwError(422, "invalid_active", "active must be 0 or 1")
	}
	if !creating && active == 0 {
		_, unresolved, err := j.row("SELECT g.group_uuid FROM journal_plot_groups AS g "+
			"JOIN journal_plot_group_members AS m ON m.group_uuid=g.group_uuid "+
			"JOIN journal_plots AS p ON p.plot_uuid=m.plot_uuid "+
			"WHERE m.plot_uuid=? AND g.resolved_at IS NULL AND g.deleted_at IS NULL "+
			"AND g.owner_user_uuid=? AND g.gateway_device_eui=? "+
			"AND p.owner_user_uuid=? AND p.gateway_device_eui=? LIMIT 1",
			plotUUID, j.p.owner.arg(), j.p.gateway, j.p.owner.arg(), j.p.gateway)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if unresolved {
			return jsvalue.Value{}, jwError(409, "plot_in_unresolved_group",
				"Resolve or edit the plot group before deactivating this plot")
		}
	}

	now := jsdate.ISOString(time.Now())
	nextVersion := int64(1)
	if !creating {
		nextVersion = int64(jwrVersion(existing)) + 1
		err = j.exec("UPDATE journal_plots SET plot_code=?,name=?,zone_uuid=?,station_code=?,crop_hint=?,area_m2=?,"+
			"active=?,sync_version=?,updated_at=? WHERE plot_uuid=? AND owner_user_uuid=? "+
			"AND gateway_device_eui=? AND sync_version=?",
			jwrArg(plotCode), jwrArg(name), zoneArg, jwrArg(station), jwrArg(cropHint), area, int64(active), nextVersion, now,
			plotUUID, j.p.owner.arg(), j.p.gateway, jwrArg(existing.Get("sync_version")))
		if err == nil {
			err = j.exec("UPDATE journal_plot_settings SET layout_code=?,updated_at=?,updated_by_principal_uuid=?,"+
				"sync_version=?,context_json=? WHERE plot_uuid=?",
				jwrArg(layout.Get("code")), now, j.p.actor, nextVersion, contextJSON, plotUUID)
		}
	} else {
		err = j.exec("INSERT INTO journal_plots (plot_uuid,plot_code,name,zone_uuid,station_code,crop_hint,area_m2,active,"+
			"sync_version,gateway_device_eui,created_at,updated_at,deleted_at,owner_user_uuid) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			plotUUID, jwrArg(plotCode), jwrArg(name), zoneArg, jwrArg(station), jwrArg(cropHint), area, int64(active),
			nextVersion, j.p.gateway, now, now, nil, j.p.owner.arg())
		if err == nil {
			err = j.exec("INSERT INTO journal_plot_settings (plot_uuid,layout_code,updated_at,updated_by_principal_uuid,"+
				"sync_version,context_json) VALUES (?,?,?,?,?,?)",
				plotUUID, jwrArg(layout.Get("code")), now, j.p.actor, nextVersion, contextJSON)
		}
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: journal_plots.gateway_device_eui, journal_plots.plot_code") {
			return jsvalue.Value{}, jwError(409, "plot_code_conflict", "Plot code is already in use")
		}
		return jsvalue.Value{}, err
	}

	row, stored, err := j.row(jwrPlotSelect, plotUUID, j.p.owner.arg(), j.p.gateway)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if !stored {
		return jsvalue.Value{}, errors.New("journal plot was not stored")
	}
	// The cloud mirror carries neither crop cycles nor the weather-source hint.
	emission, err := j.emitResource(journalPlotDTO(row, jsvalue.Arr(), false), "JOURNAL_PLOT", plotUUID, nextVersion,
		now, "JOURNAL_PLOT_UPSERTED")
	if err != nil {
		return jsvalue.Value{}, err
	}
	plot, err := j.jwrPlotDTO(plotUUID)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jwrResponse("plot", plot, creating, emission), nil
}

func (j journalWrite) jwrGroupWouldMixLayouts(plotUUID string, layout any) (bool, error) {
	owner := j.p.owner.arg()
	_, found, err := j.row("SELECT g.group_uuid FROM journal_plot_groups AS g "+
		"JOIN journal_plot_group_members AS mine ON mine.group_uuid=g.group_uuid AND mine.plot_uuid=? "+
		"JOIN journal_plots AS mine_plot ON mine_plot.plot_uuid=mine.plot_uuid "+
		"JOIN journal_plot_group_members AS other ON other.group_uuid=g.group_uuid AND other.plot_uuid<>? "+
		"JOIN journal_plots AS other_plot ON other_plot.plot_uuid=other.plot_uuid "+
		"JOIN journal_plot_settings AS s ON s.plot_uuid=other.plot_uuid "+
		"WHERE g.resolved_at IS NULL AND g.deleted_at IS NULL AND s.layout_code<>? "+
		"AND g.owner_user_uuid=? AND g.gateway_device_eui=? "+
		"AND mine_plot.owner_user_uuid=? AND mine_plot.gateway_device_eui=? "+
		"AND other_plot.owner_user_uuid=? AND other_plot.gateway_device_eui=? LIMIT 1",
		plotUUID, plotUUID, layout, owner, j.p.gateway, owner, j.p.gateway, owner, j.p.gateway)
	return found, err
}

var jwrPlotCodeSeparators = regexp.MustCompile(`[^a-z0-9]+`)

// jwrZonePlotCode derives a plot code from the zone name, as ensureZonePlot does.
func jwrZonePlotCode(name string) string {
	code := strings.Map(func(r rune) rune {
		if r >= 0x0300 && r <= 0x036f {
			return -1
		}
		return r
	}, norm.NFKD.String(name))
	code = strings.Trim(jwrPlotCodeSeparators.ReplaceAllString(jsvalue.Lower(code), "-"), "-")
	return code[:min(len(code), 80)]
}

// ensureZonePlot returns the zone's active plot, creating it on first use.
func (j journalWrite) ensureZonePlot(zoneUUID string, body jsvalue.Value) (string, error) {
	canonical, err := jwUUID(jsvalue.Str(zoneUUID), "zone_uuid", true)
	if err != nil {
		return "", err
	}
	zone, err := j.jwrOwnedZone(canonical)
	if err != nil {
		return "", err
	}
	existing, found, err := j.row("SELECT p.plot_uuid FROM journal_plots AS p WHERE p.owner_user_uuid=? "+
		"AND p.gateway_device_eui=? AND p.zone_uuid=? AND p.active=1 AND p.deleted_at IS NULL "+
		"ORDER BY p.created_at,p.plot_uuid LIMIT 1", j.p.owner.arg(), j.p.gateway, canonical)
	if err != nil {
		return "", err
	}
	if found {
		return storedOfJS(existing.Get("plot_uuid")).jsString(), nil
	}
	if !body.Get("layout_code").Truthy() {
		return "", jwError(422, "layout_required", "First use of a zone requires an explicit layout")
	}

	plotCode := jwrZonePlotCode(storedOfJS(zone.Get("name")).orString(""))
	if plotCode == "" {
		plotCode = "zone-" + canonical[:8]
	}
	_, collision, err := j.row("SELECT 1 FROM journal_plots WHERE gateway_device_eui=? AND plot_code=? AND deleted_at IS NULL",
		j.p.gateway, plotCode)
	if err != nil {
		return "", err
	}
	if collision {
		plotCode = plotCode[:min(len(plotCode), 71)] + "-" + canonical[:8]
	}
	version := jsvalue.Nil()
	if raw := body.Get("layout_version"); !jwrAbsent(raw) {
		n, err := raw.CoerceNumber()
		if err != nil {
			return "", err
		}
		version = jsvalue.Num(n)
	}
	result, err := j.savePlot(jsvalue.Obj(
		jsvalue.Property("plot_uuid", jsvalue.Str(uuid.NewString())),
		jsvalue.Property("base_sync_version", jsvalue.Num(0)),
		jsvalue.Property("plot_code", jsvalue.Str(plotCode)),
		jsvalue.Property("name", zone.Get("name")),
		jsvalue.Property("zone_uuid", jsvalue.Str(canonical)),
		jsvalue.Property("station_code", jsvalue.Nil()),
		jsvalue.Property("crop_hint", jsvalue.Nil()),
		jsvalue.Property("area_m2", jsvalue.Nil()),
		jsvalue.Property("active", jsvalue.Num(1)),
		jsvalue.Property("layout_code", body.Get("layout_code")),
		jsvalue.Property("layout_version", version),
	), "", true)
	if err != nil {
		return "", err
	}
	return result.Get("plot").Get("plot_uuid").CoerceString()
}
