package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"osi-edge/internal/jsvalue"
)

// runActive supplies these operations (account_production.go), tests their
// fakes. Journal saves and restart publication represent atomic
// replacement, including durability.
// A missing option must survive compensation as missing, not an empty value.
type accountMQTT struct{ host, password, broker, gateway sql.NullString }
type accountJournal struct {
	version                   int
	operation, kind, username string
	before, after             accountMQTT
	restartPending            bool
	link                      *accountLinkReceipt
}
type accountConfigIO interface {
	readConfig() (accountMQTT, error)
	writeConfig(accountMQTT) error
	loadJournal() (*accountJournal, error)
	saveJournal(accountJournal) error
	removeJournal() error
	syncDatabase() error
	restartQueued() bool
	publishRestart(string, jsvalue.Value) error
}
type accountChanges struct {
	link        *accountLinkIO
	active      atomic.Bool // Only account mutations claim the operation slot.
	ioMu        sync.Mutex
	io          accountConfigIO
	now         func() time.Time
	operationID func() string
	// committed runs once the farm database holds a new cloud peer or none:
	// runActive retires the cloud MQTT connection and fences sync state.
	committed func()
}

func (a *accountChanges) restartPending() bool {
	if a.active.Load() {
		return true
	}
	a.ioMu.Lock()
	defer a.ioMu.Unlock()
	j, err := a.io.loadJournal()
	return err != nil || j != nil || a.io.restartQueued() || a.active.Load()
}

type accountChangeError struct {
	status       int
	reason, text string
	applied      bool
}

func (e *accountChangeError) Error() string { return e.text }

func accountQueued(applied bool) error {
	return &accountChangeError{503, "account_restart_queued", "A gateway restart is pending; retry after the restart", applied}
}

func (a *accountChanges) persist(config accountMQTT) error {
	if a.io.writeConfig(config) == nil {
		if stored, err := a.io.readConfig(); err == nil && stored == config {
			return nil
		}
	}
	return errors.New("Unable to persist or verify MQTT configuration")
}

func (a *accountChanges) publish(j accountJournal) error {
	id := jsvalue.Trim(j.operation)
	if id == "" {
		id = "recovery"
	}
	if len(id) > 64 {
		return errors.New("Account restart request identity is missing or too long")
	}
	reason, delay := "account_unlink", 2.0
	if j.kind == "link" {
		reason, delay = "account_link", 10
	}
	name := reason + "-" + hex.EncodeToString([]byte(id)) + ".json"
	p := jsvalue.Property
	body := jsvalue.Obj(p("reason", jsvalue.Str(reason)), p("delaySeconds", jsvalue.Num(delay)), p("requestedAtEpoch", jsvalue.Num(float64(a.now().Unix()))))
	if a.io.publishRestart(name, body) != nil {
		return &accountChangeError{503, "account_restart_pending", "Account change is applied but its daemon restart request could not be published", true}
	}
	return nil
}

// Before the post-commit stamp, SQLite is the authority on which side of
// the commit a crash occurred. Never discard a stamped, mismatched receipt.
func (a *accountChanges) recover(ctx context.Context, db *farmDB, rollbackOnly bool) (*accountJournal, error) {
	j, err := a.io.loadJournal()
	if err != nil {
		return nil, errors.New("Unable to read the account-link recovery journal")
	}
	if j == nil {
		return nil, nil
	}
	if j.version != 1 || j.username == "" || (j.kind != "disconnect" && (j.kind != "link" || j.link == nil)) {
		return nil, errors.New("Invalid account-link recovery journal")
	}
	var committed bool
	err = db.withImmediateTx(ctx, func(tx *farmConn) error {
		if j.kind == "link" {
			var e error
			committed, e = j.link.matches(ctx, tx, j.username)
			if e != nil {
				return e
			}
		} else if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE username=? AND auth_mode='local')
 AND NOT EXISTS(SELECT 1 FROM sync_link_state WHERE peer_node='cloud' AND linked<>0)`, j.username).Scan(&committed); err != nil {
			return err
		}
		if j.restartPending && !committed {
			return errors.New("Account restart recovery context changed; keeping its receipt")
		}
		config := j.before
		if committed {
			config = j.after
		}
		if err := a.persist(config); err != nil {
			return err
		}
		if a.io.syncDatabase() != nil {
			return errors.New("Unable to sync account database")
		}
		if committed || !rollbackOnly {
			if err := a.publish(*j); err != nil {
				return err
			}
		}
		if a.io.removeJournal() != nil {
			return errors.New("Unable to remove the account-link recovery journal")
		}
		return nil
	})
	if err != nil || !committed {
		return nil, err
	}
	return j, nil
}

func (a *accountChanges) change(ctx context.Context, db *farmDB, j accountJournal, mutate func(*farmConn) error) error {
	if prior, err := a.recover(ctx, db, false); err != nil {
		return err
	} else if prior != nil {
		return accountQueued(true)
	}
	if a.io.restartQueued() || diagnosticRestartPending() {
		return accountQueued(false)
	}
	var started bool
	err := db.withImmediateTx(ctx, func(tx *farmConn) error {
		before, err := a.io.readConfig()
		if err != nil {
			return errors.New("Unable to read prior MQTT configuration")
		}
		j.version, j.operation, j.before = 1, a.operationID(), before
		started = true
		if a.io.saveJournal(j) != nil {
			return errors.New("Unable to save the account-link recovery journal")
		}
		if err := mutate(tx); err != nil {
			return err
		}
		return a.persist(j.after)
	})
	if err != nil {
		if started {
			if _, recoveryErr := a.recover(ctx, db, true); recoveryErr != nil {
				return &accountChangeError{503, "link_recovery_required", "Account-link configuration recovery is required; retry the operation", false}
			}
		}
		return err
	}
	if a.committed != nil {
		a.committed()
	}
	j.restartPending = true
	if a.io.syncDatabase() != nil || a.io.saveJournal(j) != nil {
		return &accountChangeError{503, "account_restart_pending", "Account change is applied; restart recovery remains pending", true}
	}
	return nil
}

// The relay loses its in-memory peer on restart. Retire the entire pending
// queue inside the ownership change, including rows beyond the relay batch.
func retireCommandAcks(ctx context.Context, tx *farmConn, at, reason string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE command_ack_outbox SET delivered_at=?,last_error=? WHERE delivered_at IS NULL`, at, reason); err != nil {
		return err
	}
	var pending bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM command_ack_outbox WHERE delivered_at IS NULL)").Scan(&pending); err != nil {
		return err
	}
	if pending {
		return errors.New("pending command answers survived account change")
	}
	return nil
}
