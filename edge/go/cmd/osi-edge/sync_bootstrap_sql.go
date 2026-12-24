package main

import "strings"

// Explicit wire columns from sync-bootstrap-build (86d3e16c). Time bounds
// use the cycle clock. Never project a complete account or device row.

const bootstrapUsersSQL = `SELECT user_uuid, username, server_username, cloud_user_id
FROM users
WHERE user_uuid IS NOT NULL`

const bootstrapZonesSQL = `SELECT iz.zone_uuid, iz.name, iz.gateway_device_eui, iz.timezone, iz.latitude, iz.longitude, iz.phenological_stage, iz.calibration_key, iz.crop_type, iz.variety, iz.soil_type, iz.irrigation_method, iz.area_m2, iz.irrigation_efficiency_pct, iz.scheduling_mode, COALESCE(iz.prediction_card_enabled, 0) AS prediction_card_enabled, iz.notes, iz.weather_source, iz.stage_started_on, iz.sync_version, iz.deleted_at, u.user_uuid, COALESCE(u.server_username, u.username) AS username
FROM irrigation_zones iz
LEFT JOIN users u ON u.id = iz.user_id`

const bootstrapSchedulesSQL = `SELECT iz.zone_uuid, s.trigger_metric, s.threshold_kpa, s.enabled, s.duration_minutes, s.response_mode, s.sync_version, s.deleted_at, s.last_applied_at
FROM irrigation_schedules s JOIN irrigation_zones iz ON iz.id = s.irrigation_zone_id`

const bootstrapDevicesSQL = `SELECT d.deveui AS device_eui, d.name, d.type_id AS type, u.user_uuid AS claimed_user_uuid, COALESCE(u.server_username, u.username) AS claimed_by_username, iz.zone_uuid, d.dendro_enabled, d.temp_enabled, d.rain_gauge_enabled, d.flow_meter_enabled, d.is_reference_tree, d.current_state, d.target_state, d.strega_model, d.sdi12_probe_profile, d.sdi12_value_count, d.sdi12_channel_layout_json, d.soil_moisture_probe_depths_json, d.soil_moisture_probe_depths_configured, d.chameleon_enabled, d.chameleon_swt1_depth_cm, d.chameleon_swt2_depth_cm, d.chameleon_swt3_depth_cm, d.gateway_device_eui, d.sync_version, d.deleted_at
FROM devices d
LEFT JOIN users u ON u.id = d.user_id
LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL`

const bootstrapWatermarkSQL = `SELECT upper(wc.deveui) AS device_eui, pullup_1_ohm, pulldown_1_ohm, series_fwd_1_ohm, series_rev_1_ohm, pullup_2_ohm, pulldown_2_ohm, series_fwd_2_ohm, series_rev_2_ohm, measured_at, method, worst_residual_pct, notes, sync_version, updated_at, deleted_at, upper(COALESCE(NULLIF(trim((SELECT gateway_device_eui
FROM devices
WHERE deveui = wc.deveui AND deleted_at IS NULL)), ''), NULLIF(trim((SELECT gateway_device_eui
FROM sync_link_state
WHERE peer_node = 'cloud')), ''))) AS gateway_device_eui, CASE WHEN deleted_at IS NULL THEN 'set' ELSE 'delete' END AS effective_op
FROM watermark_calibrations wc
ORDER BY wc.deveui`

const bootstrapValveSettingsSQL = `SELECT device_eui, strega_generation, flow_rate_lpm, flow_rate_source, default_open_minutes, scheduler_status, skip_today_date, sync_version, strftime('%Y-%m-%dT%H:%M:%fZ', updated_at) AS updated_at
FROM valve_settings`

const bootstrapConditionalSchedulesSQL = `SELECT schedule_uuid, device_eui, kind, label, weekdays_mask, start_time, fire_at, duration_minutes, timezone, enabled, once_state, deleted_at, sync_version, condition_policy_uuid, effective_from FROM valve_schedules`

const bootstrapLegacySchedulesSQL = `SELECT schedule_uuid, device_eui, kind, label, weekdays_mask, start_time, fire_at, duration_minutes, timezone, enabled, once_state, deleted_at, sync_version FROM valve_schedules WHERE condition_policy_uuid IS NULL AND effective_from IS NULL`

const bootstrapJournalSQL = `SELECT 'JOURNAL_ENTRY' AS aggregate_type, entry_uuid AS aggregate_key, sync_version
FROM journal_entries WHERE status IN ('final','voided')
UNION ALL
SELECT 'JOURNAL_VOCAB', custom_field_uuid, sync_version
FROM journal_vocab WHERE scope='custom'
UNION ALL
SELECT 'JOURNAL_PLOT', plot_uuid, sync_version FROM journal_plots
UNION ALL
SELECT 'JOURNAL_PLOT_GROUP', group_uuid, sync_version FROM journal_plot_groups`

const bootstrapPoliciesSQL = `SELECT p.policy_uuid, p.zone_uuid, p.condition_json, p.timezone, p.enabled,
  p.observation_window_minutes, p.min_interval_minutes, p.max_daily_minutes,
  p.delivery_settings_json, p.effective_from, p.sync_version, p.updated_at, p.deleted_at
FROM irrigation_policies p
LEFT JOIN irrigation_zones z ON z.zone_uuid = p.zone_uuid
ORDER BY p.policy_uuid ASC`

const bootstrapSensorSQL = `SELECT
  dd.deveui AS device_eui,
  dd.recorded_at,
  dd.swt_wm1,
  dd.swt_wm2,
  dd.swt_1,
  dd.swt_2,
  dd.swt_3,
  dd.light_lux,
  dd.ambient_temperature,
  dd.relative_humidity,
  dd.ext_temperature_c,
  dd.bat_v,
  dd.adc_ch0v,
  dd.adc_ch1v,
  dd.dendro_ratio,
  dd.dendro_mode_used,
  dd.dendro_position_raw_mm,
  dd.dendro_position_mm,
  dd.dendro_valid,
  dd.dendro_delta_mm,
  dd.dendro_stem_change_um,
  dd.dendro_saturated,
  dd.dendro_saturation_side,
  dd.rain_count_cumulative,
  dd.rain_tips_delta,
  dd.rain_mm_delta,
  dd.rain_mm_per_hour,
  dd.rain_mm_per_10min,
  dd.rain_mm_today,
  dd.rain_delta_status,
  dd.flow_count_cumulative,
  dd.flow_pulses_delta,
  dd.flow_liters_delta,
  dd.flow_liters_per_min,
  dd.flow_liters_per_10min,
  dd.flow_liters_today,
  dd.flow_delta_status,
  dd.counter_interval_seconds,
  dd.lsn50_mode_code,
  dd.lsn50_mode_label,
  dd.lsn50_mode_observed_at,
  d.irrigation_zone_id AS zone_id,
  iz.zone_uuid,
  COALESCE(d.gateway_device_eui, iz.gateway_device_eui) AS gateway_device_eui
FROM device_data dd
LEFT JOIN devices d ON d.deveui = dd.deveui AND d.deleted_at IS NULL
LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
WHERE dd.recorded_at >= ?
ORDER BY dd.recorded_at DESC
LIMIT 500`

const bootstrapDendroSQL = `SELECT
  dr.deveui AS device_eui,
  dr.position_um,
  dr.position_raw_um,
  dr.adc_v,
  dr.adc_ch0v,
  dr.adc_ch1v,
  dr.dendro_ratio,
  dr.dendro_mode_used,
  dr.bat_v,
  dr.is_valid,
  dr.invalid_reason,
  dr.is_outlier,
  dr.dendro_saturated,
  dr.dendro_saturation_side,
  dr.recorded_at,
  d.irrigation_zone_id AS zone_id,
  iz.zone_uuid,
  COALESCE(d.gateway_device_eui, iz.gateway_device_eui) AS gateway_device_eui
FROM dendrometer_readings dr
LEFT JOIN devices d ON d.deveui = dr.deveui AND d.deleted_at IS NULL
LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
WHERE dr.recorded_at >= ?
ORDER BY dr.recorded_at DESC
LIMIT 500`

const bootstrapChameleonSQL = `SELECT
  cr.deveui AS device_eui,
  cr.recorded_at,
  cr.payload_version,
  cr.status_flags,
  cr.data_invalid,
  cr.i2c_missing,
  cr.timeout,
  cr.temp_fault,
  cr.id_fault,
  cr.ch1_open,
  cr.ch2_open,
  cr.ch3_open,
  cr.temp_c,
  cr.r1_ohm_comp,
  cr.r2_ohm_comp,
  cr.r3_ohm_comp,
  cr.r1_ohm_raw,
  cr.r2_ohm_raw,
  cr.r3_ohm_raw,
  cr.array_id,
  cr.adc_ch0v,
  cr.adc_ch1v,
  cr.adc_ch4v,
  cr.bat_v,
  cr.payload_b64,
  cr.f_port,
  cr.f_cnt,
  d.irrigation_zone_id AS zone_id,
  iz.zone_uuid,
  COALESCE(d.gateway_device_eui, iz.gateway_device_eui) AS gateway_device_eui
FROM chameleon_readings cr
LEFT JOIN devices d ON d.deveui = cr.deveui AND d.deleted_at IS NULL
LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
WHERE cr.recorded_at >= ?
ORDER BY cr.recorded_at DESC
LIMIT 500`

const bootstrapDailySQL = `SELECT
  dd.deveui AS device_eui,
  dd.date,
  dd.d_max_um,
  dd.d_min_um,
  dd.mds_um,
  dd.tgr_um,
  dd.tgr_smoothed_um,
  dd.twd_um,
  dd.dr_um,
  dd.recovery_delta_um,
  dd.signal_intensity,
  dd.stress_level,
  dd.data_quality,
  dd.valid_readings_count,
  dd.computed_at,
  dd.twd_night_um,
  dd.twd_day_um,
  dd.twd_norm_night,
  dd.twd_norm_day,
  dd.mds_norm,
  dd.recovery_ratio,
  dd.recovery_ratio_smoothed,
  dd.r_delta_5day,
  dd.delta_twd_smoothed,
  dd.d_max_running_um,
  dd.d_max_time,
  dd.d_min_time,
  dd.twd_episode_active,
  dd.twd_episode_start,
  dd.twd_episode_max_um,
  dd.envelope_ref_um,
  dd.twd_method,
  dd.confidence_score,
  dd.qa_flags_json,
  dd.low_confidence_day,
  dd.tree_state_v5,
  dd.sync_version
FROM dendrometer_daily dd
WHERE dd.date >= date(?, '-120 day')
ORDER BY dd.date DESC
LIMIT 365`

const bootstrapRecommendationsSQL = `SELECT
  zdr.zone_id,
  iz.zone_uuid,
  zdr.date,
  zdr.zone_stress_summary,
  zdr.rainfall_mm,
  zdr.water_delivered_liters,
  zdr.irrigation_action,
  zdr.action_reasoning,
  zdr.recommendation_json,
  zdr.rain_suppression_active,
  zdr.recovery_verification_active,
  zdr.vpd_max_kpa,
  zdr.vpd_source,
  zdr.irrigation_window_json,
  zdr.usable_tree_count,
  zdr.low_confidence_tree_count,
  zdr.outlier_filtered_tree_count,
  zdr.zone_confidence_score,
  zdr.computed_at,
  zdr.sync_version
FROM zone_daily_recommendations zdr
LEFT JOIN irrigation_zones iz ON iz.id = zdr.zone_id
WHERE zdr.date >= date(?, '-120 day')
ORDER BY zdr.date DESC
LIMIT 365`

const bootstrapEnvironmentsSQL = `SELECT
  ze.zone_id,
  iz.zone_uuid,
  ze.date,
  ze.rainfall_mm,
  ze.flow_liters,
  ze.rain_source,
  ze.computed_at,
  ze.sync_version,
  ze.rain_coverage,
  ze.rain_selected_deveui,
  ze.rain_policy_version,
  ze.rain_quality_reasons,
  ze.rain_received_mm
FROM zone_daily_environment ze
LEFT JOIN irrigation_zones iz ON iz.id = ze.zone_id
WHERE ze.date >= date(?, '-120 day')
ORDER BY ze.date DESC
LIMIT 365`

const bootstrapAgronomySQL = `SELECT
  za.zone_id,
  iz.zone_uuid,
  za.date,
  za.et0_mm,
  za.et0_tier,
  za.et0_source,
  za.et0_station_id,
  za.location_key,
  za.kc,
  za.kc_source,
  za.kc_stage_day,
  za.stage_overrun,
  za.crop_type,
  za.phenological_stage,
  za.stage_started_on,
  za.etc_mm,
  za.hours_present,
  za.expected_hours,
  za.null_reason,
  za.computed_at,
  za.sync_version
FROM zone_daily_agronomy za
JOIN irrigation_zones iz ON iz.id = za.zone_id
WHERE za.date >= date(?, '-30 day') AND iz.deleted_at IS NULL AND iz.zone_uuid IS NOT NULL
ORDER BY za.date DESC, za.zone_id ASC
LIMIT 1000`

const bootstrapLocationsSQL = `SELECT
  gateway_device_eui,
  latitude,
  longitude,
  altitude_m,
  accuracy_m,
  hdop,
  satellites,
  fix_mode,
  status,
  source,
  native_concentratord_status,
  chirpstack_mirror_status,
  last_fix_at,
  last_good_fix_at,
  sync_version,
  updated_at
FROM gateway_locations
ORDER BY gateway_device_eui ASC`

const bootstrapEventsSQL = `SELECT
  ie.id AS event_id,
  COALESCE(json_extract(ie.payload_json, '$.event_uuid'), json_extract(ie.payload_json, '$.eventUuid'), printf('irrig-%s-%012d', substr(COALESCE(iz.gateway_device_eui, d.gateway_device_eui, 'UNKNOWN'), 1, 16), ie.id)) AS event_uuid,
  ie.user_id,
  ie.irrigation_zone_id,
  iz.zone_uuid,
  COALESCE(iz.gateway_device_eui, d.gateway_device_eui) AS gateway_device_eui,
  ie.action,
  ie.reason,
  ie.aggregate_kpa,
  ie.threshold_kpa,
  ie.duration_minutes,
  ie.valve_deveui,
  ie.payload_json,
  ie.created_at
FROM irrigation_events ie
LEFT JOIN irrigation_zones iz ON iz.id = ie.irrigation_zone_id
LEFT JOIN devices d ON d.deveui = ie.valve_deveui
WHERE ie.id >= ?
ORDER BY ie.id DESC
LIMIT 200`

const bootstrapProjectionsSQL = `SELECT projection_kind, projection_key, payload_json FROM conditional_irrigation_sync_projections ORDER BY projection_kind ASC, projection_key ASC`

const bootstrapValveRowsSQL = `SELECT vae.expectation_id,
 vae.device_eui,
 vae.command_id,
 vae.transport_json,
 vae.reconciliation_state,
 vae.trigger, (SELECT zone_uuid FROM irrigation_zones WHERE id = vae.zone_id AND deleted_at IS NULL) AS zone_uuid, strftime('%Y-%m-%dT%H:%M:%fZ',
 vae.commanded_at) AS commanded_at,
 vae.commanded_at AS commanded_at_raw, strftime('%Y-%m-%dT%H:%M:%fZ',
 vae.observed_open_at) AS observed_open_at, strftime('%Y-%m-%dT%H:%M:%fZ',
 vae.observed_close_at) AS observed_close_at, strftime('%Y-%m-%dT%H:%M:%fZ',
 vae.expected_close_at) AS expected_close_at,
 vae.expected_close_at AS expected_close_at_raw,
 vae.commanded_duration_seconds,
 vae.estimated_gross_liters,
 vae.volume_source,
 vae.cancel_reason, ac.result AS command_result, ac.result_detail AS command_result_detail
 FROM valve_actuation_expectations vae LEFT JOIN applied_commands ac ON ac.command_id = vae.command_id WHERE vae.reconciliation_state IN ('OBSERVED_COMPLETE','CANCELLED','STALE_NO_OBSERVATION','STALE_OPEN_OBSERVED') AND `

// Apply the history helper's local-only exclusion before LIMIT. An
// explicit report is local unless its original legacy schedule still matches.
var historyValvePredicate = `
NOT (vae.command_id IS NULL AND (
 (vae.commanded_duration_seconds=-1 AND vae.expected_close_at='') OR
 CASE WHEN vae.transport_json IS NULL OR vae.transport_json='' THEN 0
 WHEN json_valid(vae.transport_json)=0 THEN 1
 WHEN json_type(vae.transport_json)<>'object' THEN 1
 WHEN coalesce(json_type(vae.transport_json,'$.physical_run'),'null')='null' THEN 0
 ELSE NOT coalesce((
    vae.command_id IS NULL
    AND vae.trigger = 'on_valve_schedule'
    AND typeof(vae.commanded_duration_seconds) = 'integer'
    AND vae.commanded_duration_seconds > 0
    AND vae.commanded_duration_seconds <= 9007199254740991
    AND ` + bootstrapInstantSQL("vae.commanded_at") + `
    AND ` + bootstrapInstantSQL("vae.expected_close_at") + `
    AND json_valid(vae.transport_json) = 1
    AND json_type(vae.transport_json) = 'object'
    AND json_type(vae.transport_json,'$.physical_run') = 'object'
    AND json_extract(vae.transport_json, '$.physical_run.version') = 1
    AND json_type(vae.transport_json, '$.physical_run.version') = 'integer'
    AND json_extract(vae.transport_json, '$.physical_run.source') = 'explicit_report'
    AND json_type(vae.transport_json, '$.physical_run.source') = 'text'
    AND (json_type(vae.transport_json,'$.physical_run.earliest_possible_start_at')='null' OR (json_type(vae.transport_json,'$.physical_run.earliest_possible_start_at')='text' AND ` + bootstrapInstantSQL("json_extract(vae.transport_json,'$.physical_run.earliest_possible_start_at')") + `))
    AND (json_type(vae.transport_json,'$.physical_run.latest_possible_end_at')='null' OR (json_type(vae.transport_json,'$.physical_run.latest_possible_end_at')='text' AND ` + bootstrapInstantSQL("json_extract(vae.transport_json,'$.physical_run.latest_possible_end_at')") + `))
    AND json_type(vae.transport_json,'$.physical_run.legacy_v1_compatibility') = 'object'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.version') = 1
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.version') = 'integer'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.source') = 'preexisting_on_valve_schedule'
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.source') = 'text'
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.expectation_id') = 'text'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.expectation_id') = vae.expectation_id
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.commanded_at') = 'text'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.commanded_at') = vae.commanded_at
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.commanded_duration_seconds') = 'integer'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.commanded_duration_seconds') = vae.commanded_duration_seconds
    AND json_type(vae.transport_json, '$.physical_run.legacy_v1_compatibility.expected_close_at') = 'text'
    AND json_extract(vae.transport_json, '$.physical_run.legacy_v1_compatibility.expected_close_at') = vae.expected_close_at
  ),0) END))`

var bootstrapActuationsSQL = bootstrapValveRowsSQL + historyValvePredicate + ` ORDER BY vae.commanded_at DESC LIMIT 200`

// Only constant column expressions above are substituted.
func bootstrapInstantSQL(expr string) string {
	return strings.ReplaceAll(`(typeof(@)='text' AND
 (length(@)=20 OR (length(@) BETWEEN 22 AND 30 AND substr(@,20,1)='.'))
 AND substr(@,1,19) GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-2][0-9]:[0-5][0-9]:[0-5][0-9]'
 AND substr(@,12,2)<'24' AND substr(@,-1)='Z'
 AND (length(@)=20 OR substr(@,21,length(@)-21) NOT GLOB '*[^0-9]*')
 AND date(substr(@,1,10),'+0 days')=substr(@,1,10))`, "@", expr)
}
