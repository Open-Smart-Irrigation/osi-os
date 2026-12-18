package main

// Crop-cycle effects of seeding, harvest and manual close, their correction
// and void cascades, and the season snapshot of a closed span.

import (
	"slices"

	"github.com/google/uuid"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func (j journalWrite) jweEmitCycles(ids []string) error {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return j.emitCycles(slices.Compact(ids))
}

// jweOpenCycles lists the open memberships covering the plot on that date.
func (j journalWrite) jweOpenCycles(plotUUID jsvalue.Value, localDate string) ([]jsvalue.Value, error) {
	if jweNil(plotUUID) {
		return nil, nil
	}
	return j.rows("SELECT cc.cycle_uuid,cc.crop_code,cc.variety,cc.starts_on,cc.opened_by_entry_uuid "+
		"FROM journal_crop_cycle_plots AS ccp "+
		"JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid AND cc.deleted_at IS NULL "+
		"WHERE ccp.plot_uuid=? AND ccp.ends_on IS NULL AND cc.starts_on<=? "+
		"ORDER BY cc.starts_on DESC,cc.cycle_uuid", jweArg(plotUUID), localDate)
}

// jweLocalDate is the calendar date of a stored instant at its stored offset.
func jweLocalDate(row jsvalue.Value) (string, error) {
	at, ok := jsdate.Parse(jweText(row.Get("occurred_start")), nil)
	offset := jweNumber(row.Get("occurred_utc_offset_minutes"))
	if !ok {
		return "", jweInternal()
	}
	local, valid := jsdate.FromMilliseconds(float64(at.UnixMilli()) + offset*60000)
	if !valid {
		return "", jweInternal()
	}
	return jsdate.ISOString(local)[:10], nil
}

func (j journalWrite) jweSelectCycle(covering []jsvalue.Value, input jsvalue.Value, message string) (jsvalue.Value, error) {
	if len(covering) == 1 {
		return covering[0], nil
	}
	open := make([]jsvalue.Value, len(covering))
	for i, cycle := range covering {
		open[i] = jsvalue.Obj(
			jsvalue.Property("cycle_uuid", cycle.Get("cycle_uuid")),
			jsvalue.Property("crop_code", cycle.Get("crop_code")),
			jsvalue.Property("variety", jweNullable(cycle.Get("variety"))))
	}
	details := jsvalue.Obj(jsvalue.Property("openCycles", jsvalue.Arr(open...)))
	if wanted := input.Get("cycle_uuid"); wanted.Truthy() {
		for _, cycle := range covering {
			if jweEqual(cycle.Get("cycle_uuid"), wanted) {
				return cycle, nil
			}
		}
		return jsvalue.Value{}, jwError(422, "cycle_not_found",
			"cycle_uuid does not match an open crop cycle covering this plot", details)
	}
	return jsvalue.Value{}, jwError(422, "cycle_uuid_required", message, details)
}

// jweStampSeason writes (crop non-nil) or clears a final entry's season
// snapshot as a new version.
func (j journalWrite) jweStampSeason(entryUUID jsvalue.Value, version float64, crop, variety jsvalue.Value) error {
	err := j.exec("UPDATE journal_entries SET season_crop=?,season_variety=?,season_uuid=NULL,sync_version=?,updated_at=? "+
		"WHERE entry_uuid=? AND sync_version=?", jweArg(crop), jweArg(variety), int64(version+1), jweNow(),
		jweArg(entryUUID), int64(version))
	if err != nil {
		return err
	}
	_, err = j.emitEntry(jweText(entryUUID), "JOURNAL_ENTRY_UPSERTED", "")
	return err
}

// jweClose ends one membership and freezes the closed span's crop onto the
// plot's other entries.
func (j journalWrite) jweClose(cycle, plotUUID jsvalue.Value, endsOn, closingEntry, reason string) error {
	err := j.exec("UPDATE journal_crop_cycle_plots SET ends_on=?,closed_by_entry_uuid=?,close_reason=? "+
		"WHERE cycle_uuid=? AND plot_uuid=? AND ends_on IS NULL",
		endsOn, closingEntry, reason, jweArg(cycle.Get("cycle_uuid")), jweArg(plotUUID))
	if err != nil {
		return err
	}
	err = j.exec("UPDATE journal_crop_cycles SET sync_version=sync_version+1,updated_at=? WHERE cycle_uuid=?",
		jweNow(), jweArg(cycle.Get("cycle_uuid")))
	if err != nil {
		return err
	}
	rows, err := j.rows("SELECT entry_uuid,occurred_start,occurred_utc_offset_minutes FROM journal_entries "+
		"WHERE plot_uuid=? AND status='final' AND deleted_at IS NULL AND entry_uuid<>?", jweArg(plotUUID), closingEntry)
	if err != nil || len(rows) == 0 {
		return err
	}
	stillOpen, err := j.jweOpenCycles(plotUUID, endsOn)
	if err != nil {
		return err
	}
	startsOn := jweText(cycle.Get("starts_on"))
	for _, row := range rows {
		date, err := jweLocalDate(row)
		if err != nil {
			return err
		}
		if date < startsOn || date > endsOn || slices.ContainsFunc(stillOpen, func(other jsvalue.Value) bool {
			return jweText(other.Get("starts_on")) <= date
		}) {
			continue
		}
		version, err := j.jweSyncVersion(jweText(row.Get("entry_uuid")))
		if err != nil {
			return err
		}
		err = j.jweStampSeason(row.Get("entry_uuid"), version, cycle.Get("crop_code"), jweNullable(cycle.Get("variety")))
		if err != nil {
			return err
		}
	}
	return nil
}

// jweCascade applies a new final entry's effect on the plot's crop cycles and
// emits the touched cycles.
func (j journalWrite) jweCascade(plot jwePlot, occurrence jweOccurrence, entryUUID string,
	normalized, input jsvalue.Value) error {
	affected, err := j.jweCycleEffect(plot, occurrence.start.localDate, entryUUID, normalized, input)
	if err != nil {
		return err
	}
	return j.jweEmitCycles(affected)
}

func (j journalWrite) jweCycleEffect(plot jwePlot, localDate, entryUUID string, normalized, input jsvalue.Value) ([]string, error) {
	if jweNil(plot.plotUUID) {
		return nil, nil
	}
	activity := jweText(normalized.Get("activity_code"))
	manual := activity == "tillage_soil_work" || activity == "mowing" || activity == "plant_protection_application"
	ends := input.Get("ends_crop_cycle")
	switch {
	case jweSeeding(activity):
		return j.jweSeedingEffect(plot, localDate, entryUUID, normalized, input)
	case activity == "harvest":
	case manual && ends.Kind == jsvalue.Boolean && ends.Bool:
	default:
		return nil, nil
	}
	covering, err := j.jweOpenCycles(plot.plotUUID, localDate)
	if err != nil {
		return nil, err
	}
	reason, message := "harvest", "Multiple open crop cycles cover this plot; specify cycle_uuid to select which one this harvest closes"
	if activity != "harvest" {
		reason, message = "manual", "Multiple open crop cycles cover this plot; specify cycle_uuid to select which one this closes"
	}
	if len(covering) == 0 {
		if reason == "manual" {
			return nil, jweInternal()
		}
		return nil, nil
	}
	target, err := j.jweSelectCycle(covering, input, message)
	if err != nil {
		return nil, err
	}
	err = j.jweClose(target, plot.plotUUID, localDate, entryUUID, reason)
	return []string{jweText(target.Get("cycle_uuid"))}, err
}

func (j journalWrite) jweSeedingEffect(plot jwePlot, localDate, entryUUID string, normalized, input jsvalue.Value) ([]string, error) {
	crop, hasCrop := jweAttribute(normalized.Get("values"), "attr.crop")
	variety := jsvalue.Nil()
	if text, ok := jweAttribute(normalized.Get("values"), "attr.variety"); ok {
		variety = jsvalue.Str(text)
	}
	covering, err := j.jweOpenCycles(plot.plotUUID, localDate)
	if err != nil {
		return nil, err
	}
	action := "continue"
	if raw := input.Get("cycle_action"); !jweNil(raw) {
		text, ok := jweString(raw)
		if !ok || (text != "continue" && text != "new") {
			return nil, jweInternal()
		}
		action = text
	}
	var target jsvalue.Value
	if len(covering) != 0 {
		target, err = j.jweSelectCycle(covering, input,
			"Multiple open crop cycles cover this plot; specify cycle_uuid to select which one this seeding affects")
		if err != nil {
			return nil, err
		}
	}
	found := target.Kind == jsvalue.Object
	match := found && hasCrop && jweEqual(target.Get("crop_code"), jsvalue.Str(crop)) &&
		jweEqual(jweNullable(target.Get("variety")), variety)
	if match && action == "continue" {
		return nil, nil
	}
	if !hasCrop {
		return nil, jweInternal()
	}
	// Open before closing, so the freeze sees the new cycle on the boundary date.
	now, cycleUUID := jweNow(), uuid.NewString()
	err = j.exec("INSERT INTO journal_crop_cycles("+
		"cycle_uuid,crop_code,variety,group_uuid,opened_by_entry_uuid,starts_on,gateway_device_eui,"+
		"created_by_principal_uuid,sync_version,created_at,updated_at,deleted_at"+
		") VALUES (?,?,?,NULL,?,?,?,?,1,?,?,NULL)",
		cycleUUID, crop, jweArg(variety), entryUUID, localDate, plot.gateway, j.p.actor, now, now)
	if err != nil {
		return nil, err
	}
	err = j.exec("INSERT INTO journal_crop_cycle_plots(cycle_uuid,plot_uuid,ends_on,closed_by_entry_uuid,close_reason) "+
		"VALUES (?,?,NULL,NULL,NULL)", cycleUUID, jweArg(plot.plotUUID))
	if err != nil {
		return nil, err
	}
	affected := []string{cycleUUID}
	if found {
		if err := j.jweClose(target, plot.plotUUID, localDate, entryUUID, "reseed"); err != nil {
			return nil, err
		}
		affected = append(affected, jweText(target.Get("cycle_uuid")))
	}
	return affected, nil
}

// jweAssertCycleSync refuses a correction that would leave a cycle's dates or
// frozen crop inconsistent.
func (j journalWrite) jweAssertCycleSync(existing jsvalue.Value, occurrence jweOccurrence, normalized jsvalue.Value) error {
	original, err := jweLocalDate(existing)
	if err != nil {
		return err
	}
	changed := occurrence.start.localDate != original
	entry := jweArg(existing.Get("entry_uuid"))
	if changed {
		_, closed, err := j.row("SELECT ccp.cycle_uuid FROM journal_crop_cycle_plots AS ccp "+
			"JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid AND cc.deleted_at IS NULL "+
			"WHERE ccp.closed_by_entry_uuid=?", entry)
		if err != nil {
			return err
		}
		if closed {
			return jweInternal()
		}
	}
	if !jweSeeding(jweText(existing.Get("activity_code"))) {
		return nil
	}
	opened, found, err := j.row("SELECT cc.cycle_uuid,cc.crop_code,cc.variety,ccp.ends_on FROM journal_crop_cycles AS cc "+
		"JOIN journal_crop_cycle_plots AS ccp ON ccp.cycle_uuid=cc.cycle_uuid "+
		"WHERE cc.opened_by_entry_uuid=? AND cc.deleted_at IS NULL", entry)
	if err != nil || !found {
		return err
	}
	if changed {
		return jweInternal()
	}
	if jweNil(opened.Get("ends_on")) {
		return nil
	}
	crop, hasCrop := jweAttribute(normalized.Get("values"), "attr.crop")
	variety := jsvalue.Nil()
	if text, ok := jweAttribute(normalized.Get("values"), "attr.variety"); ok {
		variety = jsvalue.Str(text)
	}
	if hasCrop && (!jweEqual(jsvalue.Str(crop), opened.Get("crop_code")) ||
		!jweEqual(variety, jweNullable(opened.Get("variety")))) {
		return jweInternal()
	}
	return nil
}

// jweCorrectCycle carries a corrected seeding's crop and variety into the
// cycle it opened, when the entry stayed on its plot.
func (j journalWrite) jweCorrectCycle(existing jsvalue.Value, plot jwePlot, normalized jsvalue.Value) error {
	if !jweSeeding(jweText(existing.Get("activity_code"))) ||
		!jweEqual(plot.plotUUID, jweNullable(existing.Get("plot_uuid"))) {
		return nil
	}
	cycle, found, err := j.row("SELECT cycle_uuid,crop_code,variety FROM journal_crop_cycles "+
		"WHERE opened_by_entry_uuid=? AND deleted_at IS NULL", jweArg(existing.Get("entry_uuid")))
	if err != nil || !found {
		return err
	}
	crop, hasCrop := jweAttribute(normalized.Get("values"), "attr.crop")
	variety := jsvalue.Nil()
	if text, ok := jweAttribute(normalized.Get("values"), "attr.variety"); ok {
		variety = jsvalue.Str(text)
	}
	if !hasCrop || (jweEqual(jsvalue.Str(crop), cycle.Get("crop_code")) &&
		jweEqual(variety, jweNullable(cycle.Get("variety")))) {
		return nil
	}
	err = j.exec("UPDATE journal_crop_cycles SET crop_code=?,variety=?,updated_at=?,sync_version=sync_version+1 "+
		"WHERE cycle_uuid=?", crop, jweArg(variety), jweNow(), jweArg(cycle.Get("cycle_uuid")))
	if err != nil {
		return err
	}
	return j.jweEmitCycles([]string{jweText(cycle.Get("cycle_uuid"))})
}

// jweVoidCascade removes the cycle a voided seeding opened and reopens what a
// voided harvest or manual close ended.
func (j journalWrite) jweVoidCascade(entry jsvalue.Value, ack bool) ([]string, error) {
	var affected []string
	entryUUID := jweText(entry.Get("entry_uuid"))
	opened, found, err := j.row("SELECT * FROM journal_crop_cycles WHERE opened_by_entry_uuid=? AND deleted_at IS NULL", entryUUID)
	if err != nil {
		return nil, err
	}
	if found {
		dependents, err := j.jweDependents(opened, entryUUID)
		if err != nil {
			return nil, err
		}
		if len(dependents) != 0 && !ack {
			return nil, jwError(409, "cycle_has_dependents",
				"Voiding this seeding would orphan entries that inherit its crop cycle",
				jsvalue.Obj(jsvalue.Property("dependentEntryUuids", jsvalue.Arr(dependents...))))
		}
		now := jweNow()
		err = j.exec("UPDATE journal_crop_cycles SET deleted_at=?,updated_at=?,sync_version=sync_version+1 WHERE cycle_uuid=?",
			now, now, jweArg(opened.Get("cycle_uuid")))
		if err != nil {
			return nil, err
		}
		affected = append(affected, jweText(opened.Get("cycle_uuid")))
	}
	closed, err := j.rows("SELECT ccp.cycle_uuid,ccp.plot_uuid,ccp.ends_on,cc.crop_code,cc.variety,cc.starts_on,"+
		"cc.deleted_at AS cycle_deleted_at "+
		"FROM journal_crop_cycle_plots AS ccp JOIN journal_crop_cycles AS cc ON cc.cycle_uuid=ccp.cycle_uuid "+
		"WHERE ccp.closed_by_entry_uuid=?", entryUUID)
	if err != nil {
		return nil, err
	}
	for _, membership := range closed {
		if !jweNil(membership.Get("cycle_deleted_at")) {
			continue
		}
		cycle, plot := jweArg(membership.Get("cycle_uuid")), jweArg(membership.Get("plot_uuid"))
		collision, collided, err := j.row("SELECT ccp2.cycle_uuid FROM journal_crop_cycle_plots AS ccp2 "+
			"JOIN journal_crop_cycles AS cc2 ON cc2.cycle_uuid=ccp2.cycle_uuid AND cc2.deleted_at IS NULL "+
			"WHERE ccp2.plot_uuid=? AND ccp2.ends_on IS NULL AND ccp2.cycle_uuid<>?", plot, cycle)
		if err != nil {
			return nil, err
		}
		if collided {
			return nil, jwError(409, "reopen_collision",
				"Another crop cycle is already open on this plot; resolve it before reopening the voided closure",
				jsvalue.Obj(jsvalue.Property("collidingCycleUuid", collision.Get("cycle_uuid"))))
		}
		err = j.exec("UPDATE journal_crop_cycle_plots SET ends_on=NULL,closed_by_entry_uuid=NULL,close_reason=NULL "+
			"WHERE cycle_uuid=? AND plot_uuid=?", cycle, plot)
		if err != nil {
			return nil, err
		}
		err = j.exec("UPDATE journal_crop_cycles SET sync_version=sync_version+1,updated_at=? WHERE cycle_uuid=?", jweNow(), cycle)
		if err != nil {
			return nil, err
		}
		if err := j.jweUnfreeze(membership); err != nil {
			return nil, err
		}
		affected = append(affected, jweText(membership.Get("cycle_uuid")))
	}
	return affected, nil
}

// jweDependents are the entries that resolve their crop from the cycle, live
// while it is open or by its frozen snapshot after it closed.
func (j journalWrite) jweDependents(cycle jsvalue.Value, exclude string) ([]jsvalue.Value, error) {
	membership, found, err := j.row("SELECT * FROM journal_crop_cycle_plots WHERE cycle_uuid=?", jweArg(cycle.Get("cycle_uuid")))
	if err != nil || !found {
		return nil, err
	}
	rows, err := j.rows("SELECT entry_uuid,occurred_start,occurred_utc_offset_minutes,season_crop,season_variety,season_uuid "+
		"FROM journal_entries WHERE plot_uuid=? AND status='final' AND deleted_at IS NULL AND entry_uuid<>?",
		jweArg(membership.Get("plot_uuid")), exclude)
	if err != nil {
		return nil, err
	}
	var dependents []jsvalue.Value
	ends := membership.Get("ends_on")
	for _, row := range rows {
		date, err := jweLocalDate(row)
		if err != nil {
			return nil, err
		}
		if date < jweText(cycle.Get("starts_on")) {
			continue
		}
		if !jweNil(ends) && (date > jweText(ends) || !jweEqual(row.Get("season_crop"), cycle.Get("crop_code")) ||
			!jweEqual(jweNullable(row.Get("season_variety")), jweNullable(cycle.Get("variety"))) ||
			!jweNil(row.Get("season_uuid"))) {
			continue
		}
		dependents = append(dependents, row.Get("entry_uuid"))
	}
	return dependents, nil
}

// jweUnfreeze clears what closing the membership froze.
func (j journalWrite) jweUnfreeze(membership jsvalue.Value) error {
	ends := membership.Get("ends_on")
	if jweNil(ends) {
		return nil
	}
	rows, err := j.rows("SELECT entry_uuid,occurred_start,occurred_utc_offset_minutes,season_variety,sync_version "+
		"FROM journal_entries WHERE plot_uuid=? AND status='final' AND deleted_at IS NULL "+
		"AND season_uuid IS NULL AND season_crop=?",
		jweArg(membership.Get("plot_uuid")), jweArg(membership.Get("crop_code")))
	if err != nil {
		return err
	}
	variety := jweNullable(membership.Get("variety"))
	for _, row := range rows {
		if !jweEqual(jweNullable(row.Get("season_variety")), variety) {
			continue
		}
		date, err := jweLocalDate(row)
		if err != nil {
			return err
		}
		if date < jweText(membership.Get("starts_on")) || date > jweText(ends) {
			continue
		}
		err = j.jweStampSeason(row.Get("entry_uuid"), jweNumber(row.Get("sync_version")), jsvalue.Nil(), jsvalue.Nil())
		if err != nil {
			return err
		}
	}
	return nil
}
