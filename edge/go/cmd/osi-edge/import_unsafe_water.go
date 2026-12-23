package main

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strings"

	"osi-edge/internal/jsvalue"
)

// The one answer to "may this imported gateway water by itself, or by
// something it left behind?" (item 14, DESIGN.md 3.2 and 4.4). check-copy asks
// it before the first boot and the confirmation route (import_hold.go) asks it
// again, so both read the same tables with the same rules. The list the person
// confirms is this same report: its JSON names are those of the held page.

// importQuerier reads one database. Read transactions and connections satisfy it;
// pass a read transaction to get every answer from one snapshot.
type importQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// importScheduleEntry is one stored automation. Kind is weekly, once, trigger
// or conditional.
type importScheduleEntry struct {
	Kind            string  `json:"kind"`
	ID              string  `json:"id"`
	DeviceEUI       string  `json:"deviceEui,omitempty"`
	DeviceName      string  `json:"deviceName,omitempty"`
	PolicyUUID      string  `json:"policyUuid,omitempty"`
	ZoneUUID        string  `json:"zoneUuid,omitempty"`
	ZoneName        string  `json:"zoneName,omitempty"`
	Label           string  `json:"label,omitempty"`
	Enabled         bool    `json:"enabled"`
	State           string  `json:"onceState,omitempty"`
	WeekdaysMask    int64   `json:"weekdaysMask,omitempty"`
	StartTime       string  `json:"startTime,omitempty"`
	FireAt          string  `json:"fireAt,omitempty"`
	DurationMinutes int64   `json:"durationMinutes,omitempty"`
	Timezone        string  `json:"timezone,omitempty"`
	Metric          string  `json:"metric,omitempty"`
	ThresholdKPa    float64 `json:"thresholdKpa,omitempty"`
	Condition       string  `json:"condition,omitempty"`
}

// importOpening is one opening that is pending, running or uncertain. Source
// is expectation, once_intent or occurrence; an occurrence is Conditional.
type importOpening struct {
	Source          string  `json:"source"`
	ID              string  `json:"id"`
	DeviceEUI       string  `json:"deviceEui"`
	DeviceName      string  `json:"deviceName,omitempty"`
	ZoneName        string  `json:"zoneName,omitempty"`
	State           string  `json:"state"`
	Conditional     bool    `json:"conditional"`
	At              string  `json:"at,omitempty"`
	DurationMinutes float64 `json:"durationMinutes,omitempty"`
}

// importQueuedDownlink is one ChirpStack queue row that is not shown to be a
// sensor's. A multicast row has the gateway's EUI.
type importQueuedDownlink struct {
	ID         string `json:"id"`
	DeviceEUI  string `json:"deviceEui"`
	DeviceName string `json:"deviceName,omitempty"`
	FPort      int64  `json:"fPort"`
	CreatedAt  string `json:"queuedAt,omitempty"`
}

// importSnapshotPending is the purpose of a valve_snapshot_pending key.
const importSnapshotPending = "SNAPSHOT_PENDING"

// importQueuedPush is one schedule push still waiting for its valve, or one
// plan snapshot still waiting to become pushes.
type importQueuedPush struct {
	ID         string `json:"id"`
	DeviceEUI  string `json:"deviceEui"`
	DeviceName string `json:"deviceName,omitempty"`
	Purpose    string `json:"purpose"`
	FPort      int64  `json:"fPort,omitempty"`
	QueuedAt   string `json:"queuedAt,omitempty"`
}

// importReportedException is a recorded water isolation with the farm's name
// for its valve.
type importReportedException struct {
	importValveException
	DeviceName string `json:"deviceName,omitempty"`
}

// importValveStatus is one valve the farm or ChirpStack knows. Status is
// cleared, water_shut (an approved exception stands in) or uncertain.
type importValveStatus struct {
	DeviceEUI    string `json:"deviceEui"`
	Name         string `json:"name,omitempty"`
	InFarm       bool   `json:"inFarm"`
	InChirpStack bool   `json:"inChirpstack"`
	Status       string `json:"status"`
}

// unsafeWateringReport is the full list behind the verdict. Reasons holds the
// refusal codes that apply, most serious first, and is empty when the state is
// safe. It names devices: it is for the signed-in dashboard, never for a log
// or an OSI_IMPORT line.
type unsafeWateringReport struct {
	Schedules        []importScheduleEntry     `json:"schedules"`
	Openings         []importOpening           `json:"openings"`
	QueuedDownlinks  []importQueuedDownlink    `json:"queuedDownlinks"`
	QueuedPushes     []importQueuedPush        `json:"queuedPushes"`
	PendingSnapshots []importQueuedPush        `json:"pendingSnapshots"`
	Valves           []importValveStatus       `json:"valves"`
	Exceptions       []importReportedException `json:"exceptions"`
	Reasons          []importRefusal           `json:"reasons"`
}

// newUnsafeWateringReport is a report of nothing: every list is empty, none is
// nil.
func newUnsafeWateringReport() unsafeWateringReport {
	return unsafeWateringReport{
		Schedules: []importScheduleEntry{}, Openings: []importOpening{}, QueuedDownlinks: []importQueuedDownlink{},
		QueuedPushes: []importQueuedPush{}, PendingSnapshots: []importQueuedPush{}, Valves: []importValveStatus{},
		Exceptions: []importReportedException{}, Reasons: []importRefusal{},
	}
}

// refusal is the first reason, or nil when nothing is unsafe.
func (r unsafeWateringReport) refusal() error {
	if len(r.Reasons) == 0 {
		return nil
	}
	return r.Reasons[0]
}

// importValvePush is the newest push of one slot of one valve.
type importValvePush struct{ zeroCleared, oneCleared bool }

type importValvePushSlot struct {
	eui     string
	purpose string
	weekday int64
}

// checkUnsafeWatering reads the unsafe watering state of DESIGN.md 4.4 and
// changes nothing. An error means the state could not be read, which the
// caller must treat as a refusal (internal_error), never as safe.
//
// chirpstackDB nil skips the queue and the valves only ChirpStack knows. That
// report is no verdict: a caller that cannot read ChirpStack's database must
// refuse, whatever Reasons says. valveProfileIDs are the saved STREGA, STREGA
// Gen2 and UC512 profile IDs, so a renamed profile still counts; the profile
// name counts as well.
//
// An exception replaces only a missing clearing answer. It never excuses a
// queued frame, a pending opening or enabled automation. One without a name on
// either side, or of another kind, replaces nothing and refuses by itself.
func checkUnsafeWatering(ctx context.Context, farmDB, chirpstackDB importQuerier, valveExceptions []importValveException, valveProfileIDs ...string) (unsafeWateringReport, error) {
	r := newUnsafeWateringReport()
	if chirpstackDB != nil {
		if v := reflect.ValueOf(chirpstackDB); v.Kind() == reflect.Pointer && v.IsNil() {
			chirpstackDB = nil
		}
	}
	automation, err := r.readSchedules(ctx, farmDB)
	if err != nil {
		return r, err
	}
	if err := r.readOpenings(ctx, farmDB); err != nil {
		return r, err
	}
	pushes, err := r.readPushes(ctx, farmDB)
	if err != nil {
		return r, err
	}
	cleared, err := r.readValves(ctx, farmDB, chirpstackDB, valveProfileIDs, pushes)
	if err != nil {
		return r, err
	}

	approved, unapproved := map[string]bool{}, false
	for _, e := range valveExceptions {
		r.Exceptions = append(r.Exceptions, importReportedException{importValveException: e})
		if e.Kind != importWaterShut || jsvalue.Trim(e.RecordedBy) == "" || jsvalue.Trim(e.ApprovedBy) == "" {
			unapproved = true
			continue
		}
		approved[jsvalue.Upper(e.DeviceEUI)] = true
	}
	if err := r.readNames(ctx, farmDB); err != nil {
		return r, err
	}
	uncertain := false
	for i := range r.Valves {
		v := &r.Valves[i]
		switch {
		case cleared[v.DeviceEUI]:
			v.Status = "cleared"
		case approved[v.DeviceEUI]:
			v.Status = importWaterShut
		default:
			v.Status, uncertain = "uncertain", true
		}
	}
	if automation || len(r.Openings)+len(r.QueuedDownlinks)+len(r.QueuedPushes)+len(r.PendingSnapshots) > 0 {
		r.Reasons = append(r.Reasons, refuseWaterPending)
	}
	if unapproved {
		r.Reasons = append(r.Reasons, refuseExceptionUnapproved)
	}
	if uncertain {
		r.Reasons = append(r.Reasons, refuseValveUncertain)
	}
	return r, nil
}

// readSchedules lists every automation, enabled or not, and reports whether
// one could still start water. A deleted weekly or one-time schedule and a
// deleted policy are inert in every reader. The daily run (dailyZonesQuery)
// does not look at irrigation_schedules.deleted_at, so an enabled row there
// counts whether or not it is marked deleted.
func (r *unsafeWateringReport) readSchedules(ctx context.Context, farm importQuerier) (active bool, err error) {
	add := func(e importScheduleEntry, starts bool) {
		r.Schedules = append(r.Schedules, e)
		active = active || starts
	}
	err = importEach(ctx, farm, `SELECT kind, CAST(schedule_uuid AS TEXT), UPPER(device_eui), COALESCE(label,''), enabled<>0,
		COALESCE(once_state,''), COALESCE(weekdays_mask,0), COALESCE(start_time,''), COALESCE(fire_at,''),
		CAST(duration_minutes AS INTEGER), timezone, COALESCE(condition_policy_uuid,'')
		FROM valve_schedules WHERE deleted_at IS NULL ORDER BY kind DESC, schedule_uuid`, func(rows *sql.Rows) error {
		var e importScheduleEntry
		if err := rows.Scan(&e.Kind, &e.ID, &e.DeviceEUI, &e.Label, &e.Enabled, &e.State, &e.WeekdaysMask, &e.StartTime,
			&e.FireAt, &e.DurationMinutes, &e.Timezone, &e.PolicyUUID); err != nil {
			return err
		}
		if e.Kind == "ONCE" {
			e.Kind = "once"
			add(e, e.State == "PENDING")
			return nil
		}
		e.Kind = "weekly"
		add(e, e.Enabled)
		return nil
	})
	if err != nil {
		return false, err
	}
	err = importEach(ctx, farm, `SELECT CAST(s.id AS TEXT), COALESCE(z.zone_uuid,''), COALESCE(z.name,''), s.enabled<>0,
		s.trigger_metric, CAST(s.threshold_kpa AS REAL), CAST(COALESCE(s.duration_minutes,0) AS INTEGER)
		FROM irrigation_schedules s LEFT JOIN irrigation_zones z ON z.id=s.irrigation_zone_id
		WHERE s.deleted_at IS NULL OR s.enabled<>0 ORDER BY s.id`, func(rows *sql.Rows) error {
		e := importScheduleEntry{Kind: "trigger"}
		if err := rows.Scan(&e.ID, &e.ZoneUUID, &e.ZoneName, &e.Enabled, &e.Metric, &e.ThresholdKPa, &e.DurationMinutes); err != nil {
			return err
		}
		e.Label = e.Metric
		add(e, e.Enabled)
		return nil
	})
	if err != nil {
		return false, err
	}
	err = importEach(ctx, farm, `SELECT p.policy_uuid, p.zone_uuid,
		COALESCE((SELECT z.name FROM irrigation_zones z WHERE z.zone_uuid=p.zone_uuid LIMIT 1),''), p.enabled<>0, p.timezone, p.condition_json
		FROM irrigation_policies p WHERE p.deleted_at IS NULL ORDER BY p.policy_uuid`, func(rows *sql.Rows) error {
		e := importScheduleEntry{Kind: "conditional"}
		if err := rows.Scan(&e.ID, &e.ZoneUUID, &e.ZoneName, &e.Enabled, &e.Timezone, &e.Condition); err != nil {
			return err
		}
		e.PolicyUUID = e.ID
		add(e, e.Enabled)
		return nil
	})
	return active, err
}

// readOpenings lists openings that may still run. A SENT occurrence is over
// only when the expectation of the same command saw the valve close.
func (r *unsafeWateringReport) readOpenings(ctx context.Context, farm importQuerier) error {
	return importEach(ctx, farm, `SELECT 'expectation', CAST(expectation_id AS TEXT), UPPER(device_eui), reconciliation_state, COALESCE(commanded_at,''),
			CAST(COALESCE(commanded_duration_seconds,0) AS REAL)/60
			FROM valve_actuation_expectations WHERE reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')
		UNION ALL SELECT 'once_intent', CAST(i.schedule_uuid AS TEXT), UPPER(i.device_eui), i.state, COALESCE(s.fire_at,i.attempted_at,i.created_at,''),
			CAST(COALESCE(s.duration_minutes,0) AS REAL)
			FROM valve_once_dispatch_intents i LEFT JOIN valve_schedules s ON s.schedule_uuid=i.schedule_uuid
			WHERE i.state IN ('PENDING','ATTEMPTED','UNKNOWN')
		UNION ALL SELECT 'occurrence', schedule_uuid||' '||local_date||' '||local_time, UPPER(device_eui), state, COALESCE(due_at,''),
			CAST(COALESCE(effective_duration_minutes,requested_duration_minutes,0) AS REAL)
			FROM irrigation_occurrences o WHERE state IN ('PENDING','CLAIMED','RESERVED','ATTEMPTED','UNKNOWN')
			OR (state='SENT' AND NOT EXISTS (SELECT 1 FROM valve_actuation_expectations e
				WHERE e.command_id=o.command_id AND COALESCE(e.observed_close_at,'')<>''))
		ORDER BY 1,2`, func(rows *sql.Rows) error {
		var o importOpening
		if err := rows.Scan(&o.Source, &o.ID, &o.DeviceEUI, &o.State, &o.At, &o.DurationMinutes); err != nil {
			return err
		}
		o.Conditional = o.Source == "occurrence"
		r.Openings = append(r.Openings, o)
		return nil
	})
}

// readPushes lists queued pushes and pending snapshots, and returns the newest
// push of every plan slot. rowid is the insert order the plan writer uses;
// queued_at has whole seconds only. An answer that could belong to another push
// (ack_ambiguous), or to a send with an unknown outcome, clears nothing. A
// weekday plan without a weekday from 0 to 6 is kept in slot -1.
func (r *unsafeWateringReport) readPushes(ctx context.Context, farm importQuerier) (map[importValvePushSlot]importValvePush, error) {
	newest := map[importValvePushSlot]importValvePush{}
	err := importEach(ctx, farm, `SELECT push_id, UPPER(device_eui), purpose, CAST(COALESCE(weekday,-1) AS INTEGER),
		UPPER(payload_hex), state, ack_status IS 0, ack_status IS 1,
		COALESCE(julianday(acked_at)>julianday(queued_at),0), COALESCE(queued_at,''), CAST(fport AS INTEGER),
		COALESCE(error,'')='' AND COALESCE(CASE WHEN json_valid(transport_json) THEN json_extract(transport_json,'$.phase') END,'')<>'UNKNOWN'
		FROM valve_schedule_pushes ORDER BY rowid`, func(rows *sql.Rows) error {
		var slot importValvePushSlot
		var id, payload, state, queuedAt string
		var ackZero, ackOne, ackLater, plain bool
		var fPort int64
		if err := rows.Scan(&id, &slot.eui, &slot.purpose, &slot.weekday, &payload, &state, &ackZero, &ackOne, &ackLater, &queuedAt, &fPort, &plain); err != nil {
			return err
		}
		if state == "QUEUED" {
			r.QueuedPushes = append(r.QueuedPushes, importQueuedPush{ID: id, DeviceEUI: slot.eui, Purpose: slot.purpose, FPort: fPort, QueuedAt: queuedAt})
		}
		if slot.purpose == "DAYMASK_PLAN" || slot.weekday < 0 || slot.weekday > 6 {
			slot.weekday = -1
		}
		payload = strings.TrimPrefix(payload, "0X")
		answered := state == "ACKED" && ackLater && plain
		newest[slot] = importValvePush{
			zeroCleared: answered && ackZero && payload == strings.Repeat("FF", 24),
			oneCleared:  answered && ackOne && payload == "80",
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = importEach(ctx, farm, `SELECT CAST(key AS TEXT), COALESCE(updated_at,'') FROM app_settings
		WHERE CAST(key AS TEXT) LIKE 'valve_snapshot_pending:%' ORDER BY 1`, func(rows *sql.Rows) error {
		p := importQueuedPush{Purpose: importSnapshotPending}
		if err := rows.Scan(&p.ID, &p.QueuedAt); err != nil {
			return err
		}
		p.DeviceEUI = jsvalue.Upper(p.ID[len(pendingValvePlan):])
		r.PendingSnapshots = append(r.PendingSnapshots, p)
		return nil
	})
	return newest, err
}

// readValves lists every valve of either database and the queue rows for them,
// and returns the valves with a positive clearing answer for every slot of
// their generation. A valve the farm does not know, and a UC512, for which 3.2
// defines no clearing answer, are never cleared. A queue row counts unless its
// device is known to use a profile that is not a valve's.
func (r *unsafeWateringReport) readValves(ctx context.Context, farm, chirpstack importQuerier, profileIDs []string, pushes map[importValvePushSlot]importValvePush) (map[string]bool, error) {
	valves, cleared := map[string]*importValveStatus{}, map[string]bool{}
	err := importEach(ctx, farm, `SELECT UPPER(d.deveui), d.name, d.type_id, COALESCE((SELECT s.strega_generation FROM valve_settings s
			WHERE UPPER(s.device_eui)=UPPER(d.deveui) LIMIT 1),'GEN1')
		FROM devices d WHERE d.type_id IN ('STREGA_VALVE','MILESIGHT_UC512')`, func(rows *sql.Rows) error {
		var eui, name, kind, generation string
		if err := rows.Scan(&eui, &name, &kind, &generation); err != nil {
			return err
		}
		valves[eui] = &importValveStatus{DeviceEUI: eui, Name: name, InFarm: true}
		switch {
		case kind != valveType || slices.ContainsFunc(slices.Concat(r.PendingSnapshots, r.QueuedPushes),
			func(p importQueuedPush) bool { return p.DeviceEUI == eui }):
		case generation == "GEN2":
			cleared[eui] = pushes[importValvePushSlot{eui, "DAYMASK_PLAN", -1}].oneCleared
		default:
			_, unreadable := pushes[importValvePushSlot{eui, "WEEKDAY_PLAN", -1}]
			all := !unreadable
			for day := int64(0); day < 7; day++ {
				all = all && pushes[importValvePushSlot{eui, "WEEKDAY_PLAN", day}].zeroCleared
			}
			cleared[eui] = all
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if chirpstack != nil {
		sensors := map[string]bool{}
		err = importEach(ctx, chirpstack, `SELECT CASE typeof(d.dev_eui) WHEN 'blob' THEN hex(d.dev_eui) ELSE UPPER(d.dev_eui) END,
			COALESCE(d.name,''), COALESCE(d.device_profile_id,''), UPPER(COALESCE(dp.name,'')), dp.name IS NOT NULL
			FROM device d LEFT JOIN device_profile dp ON dp.id=d.device_profile_id`, func(rows *sql.Rows) error {
			var eui, name, profile, profileName string
			var named bool
			if err := rows.Scan(&eui, &name, &profile, &profileName, &named); err != nil {
				return err
			}
			known := valves[eui]
			if known == nil {
				if !strings.Contains(profileName, "STREGA") && !strings.Contains(profileName, "UC512") && !slices.Contains(profileIDs, profile) {
					sensors[eui] = named
					return nil
				}
				known = &importValveStatus{DeviceEUI: eui, Name: name}
				valves[eui] = known
			}
			known.InChirpStack = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		err = importEach(ctx, chirpstack, `SELECT CAST(id AS TEXT), CASE typeof(dev_eui) WHEN 'blob' THEN hex(dev_eui) ELSE UPPER(COALESCE(dev_eui,'')) END, CAST(f_port AS INTEGER), CAST(COALESCE(created_at,'') AS TEXT)
			FROM device_queue_item ORDER BY 4,1`, func(rows *sql.Rows) error {
			var q importQueuedDownlink
			if err := rows.Scan(&q.ID, &q.DeviceEUI, &q.FPort, &q.CreatedAt); err != nil {
				return err
			}
			if sensors[q.DeviceEUI] {
				return nil
			}
			if v := valves[q.DeviceEUI]; v != nil {
				q.DeviceName = v.Name
			}
			r.QueuedDownlinks = append(r.QueuedDownlinks, q)
			cleared[q.DeviceEUI] = false
			return nil
		})
		if err != nil {
			return nil, err
		}
		err = importEach(ctx, chirpstack, `SELECT CAST(id AS TEXT), CASE typeof(gateway_id) WHEN 'blob' THEN hex(gateway_id) ELSE UPPER(COALESCE(gateway_id,'')) END,
			CAST(f_port AS INTEGER), CAST(COALESCE(created_at,'') AS TEXT)
			FROM multicast_group_queue_item ORDER BY 4,1`, func(rows *sql.Rows) error {
			var q importQueuedDownlink
			if err := rows.Scan(&q.ID, &q.DeviceEUI, &q.FPort, &q.CreatedAt); err != nil {
				return err
			}
			r.QueuedDownlinks = append(r.QueuedDownlinks, q)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, v := range valves {
		r.Valves = append(r.Valves, *v)
	}
	slices.SortFunc(r.Valves, func(a, b importValveStatus) int { return strings.Compare(a.DeviceEUI, b.DeviceEUI) })
	return cleared, nil
}

// readNames adds the farm's device and zone names to the lists, for the person
// who reads them. No verdict depends on a name.
func (r *unsafeWateringReport) readNames(ctx context.Context, farm importQuerier) error {
	device, zone := map[string]string{}, map[string]string{}
	err := importEach(ctx, farm, `SELECT UPPER(d.deveui), COALESCE(d.name,''), COALESCE(z.name,'')
		FROM devices d LEFT JOIN irrigation_zones z ON z.id=d.irrigation_zone_id`, func(rows *sql.Rows) error {
		var eui, name, zoneName string
		if err := rows.Scan(&eui, &name, &zoneName); err != nil {
			return err
		}
		device[eui], zone[eui] = name, zoneName
		return nil
	})
	for i := range r.Schedules {
		if e := &r.Schedules[i]; e.DeviceEUI != "" {
			e.DeviceName, e.ZoneName = device[e.DeviceEUI], zone[e.DeviceEUI]
		}
	}
	for i := range r.Openings {
		o := &r.Openings[i]
		o.DeviceName, o.ZoneName = device[o.DeviceEUI], zone[o.DeviceEUI]
	}
	for _, list := range [][]importQueuedPush{r.QueuedPushes, r.PendingSnapshots} {
		for i := range list {
			list[i].DeviceName = device[list[i].DeviceEUI]
		}
	}
	for i := range r.Exceptions {
		r.Exceptions[i].DeviceName = device[jsvalue.Upper(r.Exceptions[i].DeviceEUI)]
	}
	return err
}

func importEach(ctx context.Context, db importQuerier, query string, row func(*sql.Rows) error, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
