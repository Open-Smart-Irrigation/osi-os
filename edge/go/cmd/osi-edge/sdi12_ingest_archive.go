package main

// osi-sdi12-archive store: the transmitted measurement text, its frames and the
// probe configuration of that moment, never parsed or rounded. Retention
// (liveMaintain) is a timer and is not part of ingest.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	sdi12MaxASCII       = 1500
	sdi12MaxArchiveJSON = 256 * 1024
	sdi12MinFreeBytes   = 1024 * 1024 * 1024
	sdi12DiskWarnEvery  = time.Hour
)

func sdi12FreeBytes(dir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	free := int64(stat.Bavail) * int64(stat.Bsize)
	if free < 0 || stat.Bsize <= 0 {
		return 0, errors.New("unusable statfs result")
	}
	return free, nil
}

func (s *sdi12Ingest) warnHourly(kind string, now time.Time, format string, args ...any) {
	key := "archive:" + kind
	if last, seen := s.warned[key]; seen && now.Sub(last) < sdi12DiskWarnEvery {
		return
	}
	if s.warned == nil {
		s.warned = map[string]time.Time{}
	}
	s.warned[key] = now
	log.Printf("ingest sdi12: "+format, args...)
}

// hasFreeSpace is true when archiving may proceed: a failing probe never stops
// the archive.
func (s *sdi12Ingest) hasFreeSpace(dir string, now time.Time) bool {
	probe := sdi12FreeBytes
	if s.freeBytes != nil {
		probe = s.freeBytes
	}
	free, err := probe(dir)
	if err != nil {
		s.warnHourly("probe", now, "SDI12 archive disk probe failed: %v", err)
		return true
	}
	if free >= sdi12MinFreeBytes {
		return true
	}
	s.warnHourly("low_disk", now, "SDI12 archive skipped: free disk %d bytes is below %d", free, int64(sdi12MinFreeBytes))
	return false
}

func (s *sdi12Ingest) archive(b *backend, ctx context.Context, up *sdi12Uplink, row jsvalue.Value, key string, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	data := up.decoded.Get("data_sum")
	if up.port != 2 || data.Kind != jsvalue.String {
		if up.port == 2 && up.payloadBase64.Kind == jsvalue.String {
			log.Printf("ingest sdi12: SDI12 decoded payload missing data_sum: %s", up.eui)
		}
		return nil
	}
	if clock := b.checkValveObservationClock(); clock.reason != "trusted" {
		s.warnHourly("clock", now, "SDI12 archive skipped: untrusted clock (%s)", clock.reason)
		return nil
	}
	if !s.hasFreeSpace(filepath.Dir(b.db.path), now) {
		return nil
	}

	eui := upperTrim(up.eui)
	if eui == "" {
		return errors.New("SDI12 archive requires a device identity")
	}
	raw := data.MustString()
	if len(utf16.Encode([]rune(raw))) > sdi12MaxASCII {
		return errors.New("SDI12 archive ASCII exceeds 1500 characters")
	}
	if len(up.frames) > sdi12MaxSegments {
		return errors.New("SDI12 archive invalid frame list")
	}

	normalization := jsvalue.Nil()
	profile := row.Get("sdi12_probe_profile")
	family := jsvalue.Nil()
	if sdi12Is(profile, "SENTEK_ENVIROSCAN") {
		family = jsvalue.Str("sentek_v1")
		if layout, failure := sdi12SentekLayout(row.Get("sdi12_channel_layout_json")); failure == "" && layout.triScan {
			normalization = jsvalue.Str("sentek_mixed_v1")
		}
	}
	p := jsvalue.Property
	column := func(name, source string) jsvalue.Field { return p(name, nullish(row.Get(source))) }
	contextJSON := sdi12JSON(jsvalue.Obj(p("version", jsvalue.Num(1)),
		column("probeProfile", "sdi12_probe_profile"),
		column("probeStatus", "sdi12_probe_status"),
		column("probeIdentity", "sdi12_identity"),
		column("channelLayout", "sdi12_channel_layout_json"),
		column("depths", "soil_moisture_probe_depths_json"),
		column("depthsConfigured", "soil_moisture_probe_depths_configured"),
		column("deploymentStatus", "sdi12_deployment_status"),
		column("valueCount", "sdi12_value_count"),
		column("deploymentDesiredVersion", "sdi12_deployment_desired_version"),
		column("deploymentDesiredLayoutHash", "sdi12_deployment_desired_layout_hash"),
		column("compatibleLayout", "sdi12_deployment_compatible_layout_json"),
		column("compatibleRecipe", "sdi12_deployment_compatible_recipe_json"),
		column("compatibleAt", "sdi12_deployment_compatible_at"),
		p("normalization", normalization), p("profileFamily", family)))
	framesJSON := sdi12JSON(jsvalue.Arr(up.frames...))
	if len(framesJSON) > sdi12MaxArchiveJSON || len(contextJSON) > sdi12MaxArchiveJSON {
		return errors.New("SDI12 archive JSON exceeds 256 KiB")
	}

	var recordedAt, version any
	if up.recordedAt.Kind == jsvalue.String {
		recordedAt = up.recordedAt.MustString()
	}
	if payver := up.decoded.Get("Payver"); sdi12Integer(payver) {
		version = payver.Num
	}
	columns := "deveui, recorded_at, received_at, payload_version, raw_ascii, frames_json, context_json"
	marks, conflict := "?, ?, ?, ?, ?, ?, ?", ""
	args := []any{eui, recordedAt, jsdate.ISOString(now), version, raw, framesJSON, contextJSON}
	if key != "" {
		columns, marks = columns+", uplink_key", marks+", ?"
		conflict = " ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING"
		args = append(args, key)
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO sdi12_transmissions ("+columns+") VALUES ("+marks+")"+conflict, args...)
		return err
	})
	if err != nil {
		return fmt.Errorf("%s: %w", eui, err)
	}
	return nil
}
