//go:build linux

package provision

import (
	"context"
	"database/sql"
	"errors"

	"osi-edge/internal/store"
)

// Readers of the unmigrated 0.9 ChirpStack database that travels with an
// imported card. It is a standalone DELETE-mode file and is opened only
// through store.WithReadOnlySnapshot, which refuses a WAL-mode file and any
// -wal, -shm or -journal beside it and writes nothing.
//
// ChirpStack 4.12.1 stores a UUID as its 36-character lower-case text and a
// boolean as the integer 0 or 1. Anything else is refused, not converted.
//
// The CheckImport functions that take a transaction do not open anything, so
// the host check, check-copy and provision_import can share them.

// Refusal codes of the import contract that this package decides.
const (
	ImportHoldStateInvalid        = "hold_state_invalid"
	ImportIDsMissing              = "ids_missing"
	ImportTenantMismatch          = "tenant_mismatch"
	ImportClassCPresent           = "class_c_present"
	ImportProfileUnsafe           = "profile_unsafe"
	ImportRegionUnsupported       = "region_unsupported"
	ImportLoraCloudUnacknowledged = "loracloud_unacknowledged"
	ImportMigrationFailed         = "migration_failed"
	ImportKeyChangeFailed         = "key_change_failed"
	ImportInternalError           = "internal_error"
)

// ImportRefusalError is one refused import check. Its text holds only the
// fixed code. Err keeps the cause for in-process callers; it may carry SQLite
// text and must not be printed.
type ImportRefusalError struct {
	Code string
	Err  error
}

func (e *ImportRefusalError) Error() string { return "provision: import refused: " + e.Code }

func (e *ImportRefusalError) Unwrap() error { return e.Err }

// ImportRefusalCode returns the fixed DESIGN.md §10.4 refusal code so callers
// in other packages can inspect it without depending on ImportRefusalError.
func (e *ImportRefusalError) ImportRefusalCode() string { return e.Code }

func importRefusal(code, cause string) error {
	return &ImportRefusalError{Code: code, Err: errors.New("provision: " + cause)}
}

// importStepError gives a failure the code of the step it happened in. An
// existing refusal keeps its code, and a canceled run is never reported as a
// finding about the card.
func importStepError(ctx context.Context, code string, err error) error {
	var refusal *ImportRefusalError
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return &ImportRefusalError{Code: ImportInternalError, Err: ctx.Err()}
	case errors.As(err, &refusal):
		return err
	}
	return &ImportRefusalError{Code: code, Err: err}
}

// ImportRefusalCode returns the fixed code of a failed key-only import: that
// of an ImportRefusalError, or the one the contract gives an
// OrchestrationError. It reports false for any other error, which the caller
// reports as internal_error.
func ImportRefusalCode(err error) (string, bool) {
	var refusal *ImportRefusalError
	if errors.As(err, &refusal) {
		return refusal.Code, true
	}
	var oe *OrchestrationError
	if !errors.As(err, &oe) {
		return "", false
	}
	switch oe.Phase {
	case orchPhaseCorrelate:
		if oe.Reason == orchReasonCorrelation {
			return ImportIDsMissing, true
		}
	case orchPhaseEvidence, orchPhaseClose:
		// Before the candidate, or after the post-check.
	case orchPhaseCandidate, orchPhasePreflight, orchPhasePublish, orchPhasePostCheck, phaseClaim, phaseIssue, phaseAuth, phaseStage, phaseFlush, phaseVerify:
		return ImportKeyChangeFailed, true
	default:
		// The credential session also names shared phases such as "read". From
		// the first claim on, its issuance state is no longer "none".
		if oe.Issuance != issuanceNone {
			return ImportKeyChangeFailed, true
		}
	}
	return ImportInternalError, true
}

// ReadImportTenant returns the one tenant that owns the three saved
// applications in the unmigrated copy at path. All three are read in one
// transaction. Any failure refuses as tenant_mismatch.
func ReadImportTenant(ctx context.Context, path string, apps ExpectedApplicationSlots) (string, error) {
	tenant := ""
	err := store.WithReadOnlySnapshot(ctx, path, func(ctx context.Context, tx *sql.Tx) error {
		for _, app := range []string{apps.Sensors, apps.Actuators, apps.FieldTester} {
			var raw any
			err := tx.QueryRowContext(ctx, "SELECT tenant_id FROM application WHERE id = ?", app).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return importRefusal(ImportTenantMismatch, "a saved application is missing")
			}
			if err != nil {
				return err
			}
			got, ok := raw.(string)
			if !ok || !freshUUID(got) {
				return importRefusal(ImportTenantMismatch, "an application has no valid tenant")
			}
			if tenant != "" && got != tenant {
				return importRefusal(ImportTenantMismatch, "the applications have different tenants")
			}
			tenant = got
		}
		return nil
	})
	if err != nil {
		return "", importStepError(ctx, ImportTenantMismatch, err)
	}
	return tenant, nil
}

// importCount refuses with code when the count query finds a row.
func importCount(ctx context.Context, tx *sql.Tx, code, finding, query string, args ...any) error {
	var n int64
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return importRefusal(code, finding)
	}
	return nil
}

// CheckImportDeviceClasses refuses any Class C profile (class_c_present), then
// any Class B profile or device with enabled_class NULL or <> 'A'
// (profile_unsafe): ChirpStack schedules downlinks for non-Class-A devices.
// Valid only on the unmigrated ChirpStack 4.12.1 copy; 4.20 keeps its public
// profile catalogue in device_profile.
func CheckImportDeviceClasses(ctx context.Context, tx *sql.Tx) error {
	err := importCount(ctx, tx, ImportClassCPresent, "a profile supports Class C",
		"SELECT COUNT(*) FROM device_profile WHERE supports_class_c <> 0")
	if err == nil {
		err = importCount(ctx, tx, ImportProfileUnsafe, "a profile supports Class B",
			"SELECT COUNT(*) FROM device_profile WHERE supports_class_b <> 0")
	}
	if err == nil {
		err = importCount(ctx, tx, ImportProfileUnsafe, "a device has non-A or NULL enabled_class",
			"SELECT COUNT(*) FROM device WHERE enabled_class IS NULL OR enabled_class <> 'A'")
	}
	return importStepError(ctx, ImportInternalError, err)
}

// CheckImportJoinProfiles requires OTAA and a queue flush on join of every
// profile that a device of the three OSI applications uses (profile_unsafe).
func CheckImportJoinProfiles(ctx context.Context, tx *sql.Tx, apps ExpectedApplicationSlots) error {
	return importStepError(ctx, ImportInternalError, importCount(ctx, tx, ImportProfileUnsafe, "an OSI profile lacks OTAA or queue flush on join",
		`SELECT COUNT(*) FROM device d LEFT JOIN device_profile p ON p.id = d.device_profile_id
		 WHERE d.application_id IN (?, ?, ?)
		   AND (p.id IS NULL OR p.supports_otaa IS NOT 1 OR p.flush_queue_on_activate IS NOT 1)`,
		apps.Sensors, apps.Actuators, apps.FieldTester))
}

// CheckImportProfileRegion requires EU868 of every device profile, also of
// those OSI did not create (region_unsupported).
// Valid only on the unmigrated ChirpStack 4.12.1 copy; 4.20 keeps its public
// profile catalogue in device_profile.
func CheckImportProfileRegion(ctx context.Context, tx *sql.Tx) error {
	return importStepError(ctx, ImportInternalError, importCount(ctx, tx, ImportRegionUnsupported, "a profile is not EU868",
		`SELECT COUNT(*) FROM device_profile
		 WHERE region IS NOT 'EU868'
		    OR NOT (region_config_id IS NULL OR region_config_id IN ('', 'eu868'))`))
}

// ImportLoraCloudApplications lists the applications with a LoraCloud
// integration, sorted. The table has no id column; its primary key is
// (application_id, kind).
func ImportLoraCloudApplications(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return importStrings(ctx, tx, "SELECT application_id FROM application_integration WHERE kind='LoraCloud' ORDER BY application_id")
}

func importStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
