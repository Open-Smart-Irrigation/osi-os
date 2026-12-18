package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

type disableSelection struct {
	actor  auth.Session
	scoped bool
	ids    []int64
	keys   map[string]bool
}

func (b *backend) disableAll(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	now := time.Now()
	// This node compares exp in seconds, including the exact expiry instant.
	actor, failure := auth.VerifyBearer(r.Header.Get("Authorization"), now.Unix(), b.authSecret)
	if failure != nil {
		message(w, failure.Status, failure.Message)
		return
	}
	if float64(now.UnixMilli()) >= actor.Expiration*1000 && actor.Expiration != 0 {
		message(w, 401, "Token expired")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	b.writes.RLock()
	defer b.writes.RUnlock()
	s := disableSelection{actor: actor, scoped: scopedAccess()}
	var count int
	var pending bool
	err := s.selectZones(ctx, b.db)
	if err == nil {
		count, pending, err = b.disableSelected(ctx, s, now)
	}
	if err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) {
			if refusal.status == 403 {
				message(w, 403, "Forbidden")
			} else {
				message(w, refusal.status, refusal.message)
			}
		} else {
			message(w, 500, err.Error())
		}
		return
	}
	status := 200
	if pending {
		status = 202
	}
	respond(w, status, jsvalue.Property("disabledSchedules", jsvalue.Num(float64(count))))
}

func (s disableSelection) access(ctx context.Context, db scopeQuerier) (map[string]bool, error) {
	var uuid, role storedValue
	err := db.QueryRowContext(ctx, "SELECT user_uuid,role FROM users WHERE id=? AND username=? LIMIT 1", s.actor.UserID, s.actor.Username.MustString()).Scan(&uuid, &role)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !uuid.truthy() {
		return nil, scheduleRefusal(401, "unauthorized", "Unauthorized")
	}
	if err != nil || !s.scoped {
		return nil, err
	}
	user, problem := assertFreshRole(ctx, db, uuid, role)
	if problem != nil {
		return nil, scheduleRefusal(problem.status, "scope", problem.message)
	}
	if !scopeCanMutate(user.role) {
		return nil, scheduleRefusal(403, "scope", "Forbidden")
	}
	keys, problem := zoneScopeKeys(ctx, db, user, uuid)
	if problem != nil {
		return nil, scheduleRefusal(problem.status, "scope", problem.message)
	}
	return keys, nil
}

func (s *disableSelection) selectZones(ctx context.Context, db scopeQuerier) error {
	q := "SELECT id,zone_uuid FROM irrigation_zones WHERE deleted_at IS NULL"
	var args []any
	if s.scoped {
		keys, err := s.access(ctx, db)
		if err != nil {
			return err
		}
		s.keys = keys
	} else {
		q += " AND user_id=?"
		args = append(args, s.actor.UserID)
	}
	rows, err := db.QueryContext(ctx, q+" ORDER BY id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var uuid storedValue
		if err := rows.Scan(&id, &uuid); err != nil {
			return err
		}
		if !s.scoped || scopeKeyHas(s.keys, uuid) {
			s.ids = append(s.ids, id)
		}
	}
	return rows.Err()
}

// Freeze the selection at admission. New grants never expand this request.
func (s disableSelection) discover(ctx context.Context, db scopeQuerier, fresh bool) ([]*membershipZone, map[string]struct{}, error) {
	var keys map[string]bool
	if fresh {
		var err error
		keys, err = s.access(ctx, db)
		if err != nil {
			return nil, nil, err
		}
		if s.scoped && len(s.ids) != len(s.keys) {
			return nil, nil, scheduleRefusal(404, "scope", "zone not found")
		}
	}
	var zones []*membershipZone
	required := make(map[string]struct{})
	for _, id := range s.ids {
		z, err := readMembershipZone(ctx, db, id, true)
		if err != nil {
			return nil, nil, err
		}
		if s.scoped {
			if z == nil || !scopeKeyHas(s.keys, z.uuid) || fresh && !scopeKeyHas(keys, z.uuid) {
				return nil, nil, scheduleRefusal(404, "scope", "zone not found")
			}
		} else if z == nil || z.owner.number() != s.actor.UserID {
			return nil, nil, scheduleRefusal(404, "scope", "zone not found or access denied")
		}
		zones = append(zones, z)
		z.noteWriters(func(eui string) {
			if key, ok := normalizeValveDispatchEUI(eui); ok {
				required[key] = struct{}{}
			}
		})
	}
	return zones, required, nil
}

// The caller holds writes.RLock. Reserve the entire writer set outside
// SQLite, then recheck it before and after the mutation in the same tx.
func (b *backend) disableSelected(ctx context.Context, s disableSelection, now time.Time) (int, bool, error) {
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		_, held, err := s.discover(ctx, b.db, false)
		if err != nil {
			return 0, false, err
		}
		n, pending, err := b.disableWithWriters(ctx, s, held, now)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			return n, pending, err
		}
	}
	return 0, false, scheduleRefusal(409, "membership_drift", "affected valve membership kept changing; retry lifecycle operation")
}

func (b *backend) disableWithWriters(ctx context.Context, s disableSelection, held map[string]struct{}, now time.Time) (int, bool, error) {
	unlock, err := b.valves.lockPolicy(ctx, held)
	if errors.Is(err, errValvePolicyBusy) {
		return 0, false, scheduleRefusal(409, "valves_busy", err.Error())
	}
	if err != nil {
		return 0, false, err
	}
	defer unlock()
	type intent struct{ eui, generation string }
	var clears []intent
	count := 0
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		check := func() ([]*membershipZone, error) {
			zones, required, err := s.discover(ctx, tx, true)
			if err != nil {
				return nil, err
			}
			for key := range required {
				if _, ok := held[key]; !ok {
					return nil, &membershipDrift{required}
				}
			}
			return zones, nil
		}
		zones, err := check()
		if err != nil {
			return err
		}
		if err := membershipLinkFence(ctx, tx); err != nil {
			return err
		}
		at := valveISO(now)
		changed := make(map[string]bool)
		for _, z := range zones {
			if z.policy.Truthy() {
				if err := pauseMembershipPolicy(ctx, tx, z.policy.Get("policy_uuid").MustString(), "disable_all", at); err != nil {
					return err
				}
				if z.policy.Get("enabled").Truthy() {
					changed[z.uuid.jsString()] = true
				}
			}
			result, err := tx.ExecContext(ctx, `UPDATE irrigation_schedules SET enabled=0,sync_version=COALESCE(sync_version,0)+1,updated_at=?
 WHERE irrigation_zone_id=? AND deleted_at IS NULL AND enabled=1`, at, z.id)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				changed[z.uuid.jsString()] = true
			}
		}
		count = len(changed)
		for _, z := range zones {
			if !z.policy.Truthy() {
				continue
			}
			_, err := prepareDailyClears(ctx, tx, z.policy.Get("policy_uuid").MustString(), now, func(eui, generation string) { clears = append(clears, intent{eui, generation}) })
			if err != nil {
				return err
			}
		}
		_, err = check()
		return err
	})
	if err != nil {
		return 0, false, err
	}
	// This node has no transport: the prepared clears stay queued for the
	// valve clock tick. Recording cannot acknowledge or undo a committed plan,
	// even if the observer fails.
	if b.recordValve != nil {
		for _, c := range clears {
			_ = b.recordValve(c.eui, "lifecycle_clear", weekdayFrames([7][]planWindow{}, c.generation, false))
		}
	}
	return count, len(clears) > 0, nil
}
