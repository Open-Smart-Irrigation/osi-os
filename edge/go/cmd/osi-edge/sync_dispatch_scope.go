package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"osi-edge/internal/jsvalue"
)

var dispatchBCrypt = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$.{53}$`)

// Application decisions are terminal NACKs. SQLite failures instead escape
// the transaction so the caller never records a decision for a failed write.
type scopeDecision struct {
	version  int64
	reason   string
	conflict bool
}

func (s *scopeDecision) matches(base int64) bool {
	if s.version == base {
		return true
	}
	s.reason = fmt.Sprintf("base_sync_version conflict: expected %d", s.version)
	s.conflict = true
	return false
}

func (c localDelivery) applyScoped(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	var s scopeDecision
	var err error
	switch c.kind {
	case "UPSERT_SCOPED_USER", "RESET_SCOPED_USER_PASSWORD":
		err = c.user(ctx, tx, &s)
	case "UPSERT_USER_ZONE_ASSIGNMENT", "DELETE_USER_ZONE_ASSIGNMENT":
		err = c.assignment(ctx, tx, &s, "zone")
	default:
		err = c.assignment(ctx, tx, &s, "plot")
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	status, result := "ACKED", "APPLIED"
	if s.reason != "" {
		status, result = "NACKED", "REJECTED_PERMANENT"
		if s.conflict {
			result = "CONFLICT"
		}
	} else {
		s.version = c.base + 1
	}
	ack := jsvalue.Obj(jsvalue.Property("commandId", jsvalue.Num(float64(c.id))), jsvalue.Property("commandType", jsvalue.Str(c.kind)), jsvalue.Property("effectKey", jsvalue.Str(c.effect)),
		jsvalue.Property("status", jsvalue.Str(status)), jsvalue.Property("result", jsvalue.Str(result)), jsvalue.Property("appliedSyncVersion", jsvalue.Num(float64(s.version))),
		jsvalue.Property("duplicate", jsvalue.Bool(false)), jsvalue.Property("gatewayDeviceEui", jsvalue.Str(c.gateway)), jsvalue.Property("appliedAt", jsvalue.Str(c.stamp)))
	if s.reason != "" {
		ack.Set(jsvalue.Property("reason", jsvalue.Str(s.reason)))
	} else {
		ack.Set(jsvalue.Property("resourceUuid", jsvalue.Str(c.key)))
		hash := sha256.Sum256([]byte(rainCanonicalJSON(c.payload)))
		ack.Set(jsvalue.Property("payloadHash", jsvalue.Str(fmt.Sprintf("%x", hash))))
	}
	return ack, nil
}

// user stamps users.updated_at with the write time, as the shipped module does
// inside its transaction: c.stamp is taken before the writer locks, and a
// session issued while the delivery waits must end too (#876).
func (c localDelivery) user(ctx context.Context, tx *farmConn, s *scopeDecision) error {
	var role string
	var disabled sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT role,disabled_at,sync_version FROM users WHERE user_uuid=?", c.key).Scan(&role, &disabled, &s.version)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	r := c.resource
	hash := r.Get("password_hash")
	if c.kind == "RESET_SCOPED_USER_PASSWORD" {
		password := dispatchText(hash)
		if password == "" {
			s.reason = "password_hash is required"
			return nil
		}
		if !dispatchBCrypt.MatchString(password) {
			s.reason = "password_hash must be BCrypt"
			return nil
		}
		if !exists {
			s.reason = "Scoped user not found"
			return nil
		}
		if !s.matches(c.base) {
			return nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET password_hash=?,username=username,sync_version=?,updated_at=? WHERE user_uuid=?", password, c.base+1, timestamp(), c.key)
		return err
	}
	if upperTrim(dispatchText(r.Get("gateway_device_eui"))) != c.gateway {
		s.reason = "Command resource gateway does not match this gateway"
		return nil
	}
	name := dispatchText(r.Get("username"))
	if name == "" {
		s.reason = "username is required"
		return nil
	}
	next := r.Get("role").OrEmpty().MustString()
	if len(jsvalue.Str(name).Text) > 64 || r.Get("role").Kind != jsvalue.String || (next != "admin" && next != "viewer" && next != "researcher") {
		s.reason = "Scoped user fields are invalid"
		return nil
	}
	if !s.matches(c.base) {
		return nil
	}
	var off, password any
	if v := r.Get("disabled_at"); v.Kind != jsvalue.Null && v.Kind != jsvalue.Undefined {
		off = v.MustString()
	}
	if role == "admin" && !disabled.Valid && (next != "admin" || off != nil) {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE role='admin' AND disabled_at IS NULL").Scan(&n); err != nil {
			return err
		}
		if n <= 1 {
			s.reason = "Cannot disable or demote the last enabled admin"
			return nil
		}
	}
	if hash.Kind != jsvalue.Null && hash.Kind != jsvalue.Undefined {
		text := hash.MustString()
		if !dispatchBCrypt.MatchString(text) {
			s.reason = "password_hash must be BCrypt"
			return nil
		}
		password = text
	}
	if exists {
		_, err = tx.ExecContext(ctx, `UPDATE users SET username=?,role=?,disabled_at=?,sync_version=?,password_hash=COALESCE(?,password_hash),updated_at=? WHERE user_uuid=?`, name, next, off, c.base+1, password, timestamp(), c.key)
	} else {
		if password == nil {
			s.reason = "New scoped user requires password_hash"
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO users(username,password_hash,created_at,updated_at,user_uuid,edge_originated,role,disabled_at,sync_version) VALUES(?,?,?,?,?,1,?,?,?)`, name, password, c.stamp, c.stamp, c.key, next, off, c.base+1)
	}
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: users.username") {
		s.reason = "Username is already in use"
		return nil
	}
	return err
}

// kind is selected by the dispatch allowlist, never by a payload field.
func (c localDelivery) assignment(ctx context.Context, tx *farmConn, s *scopeDecision, kind string) error {
	table := "user_" + kind + "_assignments"
	column := kind + "_uuid"
	var gateway sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT sync_version,gateway_device_eui FROM "+table+" WHERE assignment_uuid=?", c.key).Scan(&s.version, &gateway)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if strings.HasPrefix(c.kind, "DELETE_") {
		if !exists || upperTrim(gateway.String) != c.gateway {
			s.reason = "Scoped assignment not found"
			return nil
		}
		if !s.matches(c.base) {
			return nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET deleted_at=?,sync_version=?,updated_at=? WHERE assignment_uuid=?", c.stamp, c.base+1, c.stamp, c.key)
		return err
	}
	r := c.resource
	if upperTrim(dispatchText(r.Get("gateway_device_eui"))) != c.gateway {
		s.reason = "Command resource gateway does not match this gateway"
		return nil
	}
	user := jsvalue.Lower(dispatchText(r.Get("user_uuid")))
	resource := jsvalue.Lower(dispatchText(r.Get(column)))
	for _, v := range []struct{ name, value string }{{"user_uuid", user}, {column, resource}} {
		if v.value == "" {
			s.reason = v.name + " is required"
			return nil
		}
		if !dispatchUUID(v.value) {
			s.reason = v.name + " must be a contract UUID"
			return nil
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE user_uuid=?", user).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		s.reason = "Scoped user not found"
		return nil
	}
	if !s.matches(c.base) {
		return nil
	}
	var by any
	if v := r.Get("assigned_by_user_uuid"); v.Truthy() {
		by = rainArg(v)
	}
	if exists {
		_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET user_uuid=?,"+column+"=?,assigned_by_user_uuid=?,gateway_device_eui=?,sync_version=?,updated_at=?,deleted_at=NULL WHERE assignment_uuid=?", user, resource, by, c.gateway, c.base+1, c.stamp, c.key)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO "+table+"(assignment_uuid,user_uuid,"+column+",assigned_by_user_uuid,gateway_device_eui,sync_version,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", c.key, user, resource, by, c.gateway, c.base+1, c.stamp, c.stamp)
	}
	return err
}
