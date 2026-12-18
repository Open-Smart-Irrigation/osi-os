package main

import (
	"context"
	"errors"
	"path/filepath"

	"osi-edge/internal/farmboot"
)

// farmBootInput is what the in-process provider hands the open: the ownership
// evidence and the gateway value the boot data statements take. The gateway
// is a claim by the caller, normalised as the frozen boot node does; it does
// not establish an identity. There is no environment or UCI fallback for it.
type farmBootInput struct {
	farmboot.OwnershipRequest
	GatewayEUI string
}

// farmBootProvider supplies, in process, the ownership evidence for one farm
// database: the independently approved reference, the owner's claims about the
// staged set, the lock and hold paths and a recheck, plus the gateway input. The
// evidence is a claim by the caller; it does not prove where the stage came
// from.
type farmBootProvider func(ctx context.Context, path string) (farmBootInput, error)

// productionFarmBoot creates the database from the pinned 0.9 seed on a fresh
// card, opens a database that matches the 0.9 reference, and refuses anything
// else (farm_boot_production.go). There is no environment flag or
// command-line option that replaces it; a nil provider refuses to open the
// farm database.
var productionFarmBoot farmBootProvider = productionFarmBootInput

var (
	errFarmBootUnavailable = errors.New("farm boot: no approved ownership evidence is available")
	errFarmBootPath        = errors.New("farm boot: the evidence names another database")
)

// openOwnedFarmDB takes ownership of the staged database, checks it against
// the reference and opens it for the runtime through the guarded opener, so the
// identity, hold and generation checks run after the writable connection exists
// and before WAL, health, sessions or workers. With the lease held it then runs
// the boot data statements on one reserved connection, before the caller starts
// the watchdog, sessions, timers, transports or HTTP. The opener's WAL and
// health writes precede that transaction and are not part of its atomicity. A
// missing or failing provider is one fixed error. The returned lease must be
// closed after the database and every worker have stopped; on any error the
// reserved connection is closed first, then the database, then the lease, and
// nothing is left open.
func openOwnedFarmDB(ctx context.Context, path string, provide farmBootProvider) (*farmDB, *farmboot.Lease, error) {
	if provide == nil {
		return nil, nil, errFarmBootUnavailable
	}
	in, err := provide(ctx, path)
	if err != nil {
		return nil, nil, errFarmBootUnavailable
	}
	req := in.OwnershipRequest
	absolute, err := filepath.Abs(path)
	if err != nil || req.DBPath != absolute {
		return nil, nil, errFarmBootPath
	}
	var db *farmDB
	lease, err := farmboot.AcquireAndHandoff(ctx, req,
		func(ctx context.Context, dbPath string, postConnect func(context.Context) error) error {
			opened, err := openDBGuarded(ctx, dbPath, postConnect)
			if opened != nil {
				db = opened
			}
			return err
		},
		func() error {
			if db == nil {
				return nil
			}
			closing := db
			db = nil
			return closing.Close()
		})
	if err != nil {
		return nil, nil, err
	}
	if err := applyFarmBootDML(ctx, db, in.GatewayEUI); err != nil {
		dbErr := db.Close()
		leaseErr := lease.Close()
		var failure *farmboot.BootDMLError
		if errors.As(err, &failure) {
			out := *failure
			out.CloseFailed = out.CloseFailed || dbErr != nil || leaseErr != nil
			err = &out
		}
		return nil, nil, err
	}
	return db, lease, nil
}

// applyFarmBootDML reserves the database's one connection, runs the boot data
// statements on it and releases it before returning, so the gate is free when
// the caller closes the database after a failure. A close failure after a
// successful commit is reported as a committed refusal: the data stands, but
// startup is held.
func applyFarmBootDML(ctx context.Context, db *farmDB, gateway string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return &farmboot.BootDMLError{Phase: "connection", Detail: "acquire", Outcome: farmboot.BootDMLNoChange}
	}
	applyErr := farmboot.ApplyBootDML(ctx, conn.Conn, farmboot.BootDMLRequest{GatewayEUI: gateway})
	closeErr := conn.Close()
	if applyErr != nil {
		var failure *farmboot.BootDMLError
		if !errors.As(applyErr, &failure) {
			failure = &farmboot.BootDMLError{Phase: "update", Detail: "unknown", Outcome: farmboot.BootDMLUncertain}
		}
		out := *failure
		out.CloseFailed = out.CloseFailed || closeErr != nil
		return &out
	}
	if closeErr != nil {
		return &farmboot.BootDMLError{Phase: "connection", Detail: "close", Outcome: farmboot.BootDMLCommitted, CloseFailed: true}
	}
	return nil
}
