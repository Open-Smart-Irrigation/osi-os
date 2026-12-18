//go:build linux

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/farmboot"
)

// The boot data statements as the runtime reaches them: through the real
// openOwnedFarmDB and runActive over disposable staged copies of the pinned
// seed, with the evidence and the gateway supplied in process. Each case says
// whether the statements ran and what the opener's own WAL and health writes,
// which come first and are outside the statements' transaction, left behind.

// farmBootInputProvider lifts an ownership-only provider to the provider type,
// with no gateway input. The older tests use it unchanged.
func farmBootInputProvider(provide func(context.Context, string) (farmboot.OwnershipRequest, error)) farmBootProvider {
	return func(ctx context.Context, path string) (farmBootInput, error) {
		req, err := provide(ctx, path)
		return farmBootInput{OwnershipRequest: req}, err
	}
}

// farmDMLInject installs a provider whose evidence is farmBootOwnership's and
// whose gateway input is the given text.
func farmDMLInject(t *testing.T, gateway string) {
	t.Helper()
	previous := productionFarmBoot
	productionFarmBoot = func(ctx context.Context, path string) (farmBootInput, error) {
		req, err := farmBootOwnership(ctx, path)
		return farmBootInput{OwnershipRequest: req, GatewayEUI: gateway}, err
	}
	t.Cleanup(func() { productionFarmBoot = previous })
}

const farmDMLGateway = "0016C001F1000001"

// farmDMLRows stages one user, zone and event that every kind of fill applies
// to, inserted while the farm is unlinked so no outbox row is written.
var farmDMLRows = []string{
	`INSERT INTO users(id, username, password_hash, created_at) VALUES (1,'u1','h','2026-01-01T00:00:00Z')`,
	`UPDATE users SET user_uuid = NULL, server_offline_verifier_version = NULL WHERE id = 1`,
	`INSERT INTO irrigation_zones(id, name, user_id) VALUES (1,'z1',1)`,
	`UPDATE irrigation_zones SET zone_uuid = NULL, gateway_device_eui = NULL, sync_version = 0, scheduling_mode = '' WHERE id = 1`,
	`INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at) VALUES (1,1,1,'OPEN','2026-03-01 00:00:00')`,
}

// farmDMLExec runs staging statements on the fixture before the evidence is
// taken, in the default rollback-journal mode, and leaves no sidecar.
func farmDMLExec(t *testing.T, dbPath string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("staging statement: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// farmDMLRead reads one value through a read-only connection.
func farmDMLRead(t *testing.T, dbPath, query string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=query_only(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out sql.NullString
	if err := db.QueryRow(query).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return out.String
}

func TestFarmBootDMLStartupIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Run("the data commits on the reserved connection before any runtime effect and the setting is restored", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		farmDMLExec(t, dbPath, farmDMLRows...)
		farmDMLInject(t, " 0016c001f1000001 ")
		lock := filepath.Join(root, "var", "lock", "osi-edge-boot.lock")

		db, lease, err := openOwnedFarmDB(ctx, dbPath, productionFarmBoot)
		if err != nil {
			t.Fatalf("openOwnedFarmDB: %v", err)
		}
		defer lease.Close()
		defer db.Close()
		if !farmOwnLockBusy(lock) {
			t.Fatal("the lease does not hold the lock after the data statements")
		}
		var user, zone, gateway, event sql.NullString
		var synchronous int
		for query, dest := range map[string]any{
			"SELECT user_uuid FROM users WHERE id = 1":                     &user,
			"SELECT zone_uuid FROM irrigation_zones WHERE id = 1":          &zone,
			"SELECT gateway_device_eui FROM irrigation_zones WHERE id = 1": &gateway,
			"SELECT event_uuid FROM irrigation_events WHERE id = 1":        &event,
			"PRAGMA synchronous": &synchronous,
		} {
			if err := db.QueryRowContext(ctx, query).Scan(dest); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		if len(user.String) != 32 || len(zone.String) != 32 || user.String == zone.String || gateway.String != farmDMLGateway || event.String != "irrig-"+farmDMLGateway+"-000000000000001" {
			t.Fatalf("the statements did not run as expected: user %q zone %q gateway %q event %q", user.String, zone.String, gateway.String, event.String)
		}
		if synchronous != 1 {
			t.Fatalf("synchronous = %d, want the runtime's NORMAL (1) restored", synchronous)
		}
		if farmBootCapture(t, root, dbPath).marker {
			t.Fatal("a session marker was written before the caller started anything")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		if farmOwnLockBusy(lock) {
			t.Fatal("the lock is still held after the lease closed")
		}
	})
	t.Run("runActive reaches the listener only after the data committed", func(t *testing.T) {
		_, dbPath := farmBootFixture(t, false)
		farmDMLExec(t, dbPath, farmDMLRows...)
		farmDMLInject(t, farmDMLGateway)
		err := farmBootRun(t)
		if !reachedInvalidBind(err) {
			t.Fatalf("runActive did not reach the deliberate bind failure: %v", err)
		}
		if got := farmDMLRead(t, dbPath, "SELECT gateway_device_eui FROM irrigation_zones WHERE id = 1"); got != farmDMLGateway {
			t.Fatalf("zone gateway = %q after the run", got)
		}
	})
	t.Run("an invalid gateway binds NULL and the intended no-EUI state is accepted", func(t *testing.T) {
		_, dbPath := farmBootFixture(t, false)
		farmDMLExec(t, dbPath, farmDMLRows...)
		farmDMLInject(t, "not a gateway")
		if err := farmBootRun(t); !reachedInvalidBind(err) {
			t.Fatalf("runActive refused the NULL-gateway state: %v", err)
		}
		if farmDMLRead(t, dbPath, "SELECT typeof(gateway_device_eui) || typeof(user_uuid) FROM irrigation_zones, users WHERE irrigation_zones.id = 1 AND users.id = 1") != "nulltext" {
			t.Fatal("the gateway was not left NULL, or the user UUID was not filled")
		}
	})
	t.Run("a failing statement refuses before any worker and leaves only the opener's writes", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		collision := `INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at, event_uuid) VALUES (2,1,1,'OPEN','2026-03-01 00:00:00','irrig-` + farmDMLGateway + `-000000000000001')`
		farmDMLExec(t, dbPath, append(slices.Clone(farmDMLRows), collision)...)
		farmDMLInject(t, farmDMLGateway)
		lock := filepath.Join(root, "var", "lock", "osi-edge-boot.lock")

		err := farmBootRun(t)
		var failure *farmboot.BootDMLError
		if !errors.As(err, &failure) || failure.Phase != "update" || failure.Detail != "statement_20" || failure.Outcome != farmboot.BootDMLRolledBack || failure.CloseFailed || failure.RestoreFailed || failure.RollbackFailed {
			t.Fatalf("runActive returned %v (invalid bind reached: %t), want update/statement_20 rolled_back with clean cleanup", err, reachedInvalidBind(err))
		}
		text := fmt.Sprintf("%v|%+v|%#v", err, err, err)
		for _, leak := range []string{root, dbPath, "UPDATE", "irrigation_", "UNIQUE"} {
			if strings.Contains(text, leak) {
				t.Fatalf("the refusal leaks %q", leak)
			}
		}
		after := farmBootCapture(t, root, dbPath)
		if after.marker {
			t.Fatal("a worker or session effect ran after the refusal")
		}
		if !after.walHeader {
			t.Fatal("the opener's WAL write did not precede the data statements: the label in this test is wrong")
		}
		if farmOwnLockBusy(lock) {
			t.Fatal("the lock is still held after the refusal")
		}
		// The data did not move: the transaction rolled back, the opener's WAL
		// and health writes stand.
		for query, want := range map[string]string{
			"SELECT typeof(user_uuid) FROM users WHERE id = 1":                     "null",
			"SELECT typeof(gateway_device_eui) FROM irrigation_zones WHERE id = 1": "null",
			"SELECT typeof(event_uuid) FROM irrigation_events WHERE id = 1":        "null",
		} {
			if got := farmDMLRead(t, dbPath, query); got != want {
				t.Fatalf("%s = %q after the rolled-back run, want %q", query, got, want)
			}
		}
	})
	t.Run("with no production provider the staged data is untouched and nothing opens", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		farmDMLExec(t, dbPath, farmDMLRows...)
		before := farmBootCapture(t, root, dbPath)
		previous := productionFarmBoot
		productionFarmBoot = nil
		t.Cleanup(func() { productionFarmBoot = previous })
		if err := farmBootRun(t); !errors.Is(err, errFarmBootUnavailable) {
			t.Fatalf("runActive returned %v, want the fail-closed refusal", err)
		}
		after := farmBootCapture(t, root, dbPath)
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) || after.walHeader || after.marker {
			t.Fatal("the refusal changed the farm")
		}
	})
}
