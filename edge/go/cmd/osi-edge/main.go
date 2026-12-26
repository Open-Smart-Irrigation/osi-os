package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/noderoots"

	_ "modernc.org/sqlite"
)

func main() {
	os.Exit(dispatch(os.Args[1:], os.Stderr, dispatchHandlers{
		runtime: runRuntime,
		tls:     func() int { return runTLSCheck(os.Stdout, nil) },
		provision: func() int {
			return runProvisionImportKeyOnly(context.Background(), os.Stderr, productionImportProvider)
		},
		fresh: func() int { return runProvisionFresh(context.Background(), os.Stderr, productionFreshProvider) },
	}))
}

func runRuntime() int {
	if err := run(); err != nil {
		log.Fatal(err)
	}
	return 0
}

func run() error {
	if err := loadNodeRedEnvFile(imagePath("/srv/node-red/.chirpstack.env")); err != nil {
		return err
	}
	jsdate.SetProcessZone(resolveProcessZone())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Go is the only backend: there is no selection file, no Node-RED process
	// guard and no fallback. The check before each broker dial only stops a
	// dial once the process is shutting down.
	return runActive(ctx, func() error { return ctx.Err() })
}

func runActive(ctx context.Context, beforeDial func() error) (retErr error) {
	path := os.Getenv("OSI_EDGE_DB")
	if path == "" {
		path = imagePath("/data/db/farming.db")
	}
	db, lease, err := openOwnedFarmDB(ctx, path, productionFarmBoot)
	if err != nil {
		return err
	}
	// Registered before the database and workers, so the deferred calls run
	// workers first, then the database, then the lease (the flock) last.
	defer func() {
		if closeErr := lease.Close(); closeErr != nil {
			retErr = errors.Join(retErr, closeErr)
		}
	}()
	db.startup = startStartupHealth(ctx, func(ctx context.Context) (string, string) {
		return runStartupCheck(ctx, db)
	}, startupCheckTimeout, startupRetryDelay)
	// The check is joined before the database closes, on cancellation too, so
	// its reader is gone before the writer and the lease.
	defer closeOnCancellation(ctx, "SQLite", func() error {
		db.startup.stop()
		return db.Close()
	})()
	startDBWatchdog(ctx, db)
	refreshSessionsOnce(ctx, db)

	address := os.Getenv("OSI_EDGE_HTTP_ADDR")
	if address == "" {
		address = ":1880"
	}
	guiDir := os.Getenv("OSI_EDGE_GUI_DIR")
	if guiDir == "" {
		guiDir = "/usr/lib/node-red/gui"
	}
	b := &backend{guiDir: guiDir, db: db, testHooks: os.Getenv("OSI_EDGE_TEST_HOOKS") == "1", ingest: ingest.New()}
	// Looked at once: a confirmed import takes effect with the reboot.
	b.importHeld = importHoldPresent()
	// weather-provider-tick's transport, chosen once before any timer starts
	// (weather_transport.go). The guard's exit line is written after the
	// timers stop.
	b.weatherHTTP, b.weatherGuard = newWeatherHTTP(b.testHooks, testing.Testing(), os.Getenv("OSI_EDGE_DATA_ROOT"),
		func() string { return os.Getenv("OSI_EDGE_TEST_WEATHER_ADDR") })
	defer b.weatherGuard.close()
	// The zone environment and dendrometer providers share that choice and guard.
	b.forecastHTTP = newForecastHTTP(b.testHooks, testing.Testing(), os.Getenv("OSI_EDGE_DATA_ROOT"), b.weatherGuard)
	if b.importHeld {
		if err := b.enterImportHold(); err != nil {
			return err
		}
	}
	// crash-loop-startup-inject: once, 0.5 s from here, after the farm boot and
	// before the local MQTT wait (crash_loop.go).
	defer productionCrashLoop.arm(ctx, b.testHooks)()
	b.fan.sysfs = runtimeFanRoot(b.testHooks)
	b.systemReboot = deviceReboot(b.testHooks)
	b.healthSampling = b.fan.sysfs != "" // the same rule for procfs
	b.exportDir = runtimeExportDir()
	// An earlier process may have left a manual speed, and a failed start never
	// reaches the safety timer. A failed hand-back is retried on the way out.
	if err := b.fan.enforceThermalSafety(); err != nil {
		log.Printf("fan: %v", err)
	}
	// Runs as soon as ctx is cancelled, and on every other return.
	defer closeOnCancellation(ctx, "fan", b.fan.shutdown)()
	b.wireCloud(path, noderoots.Pool())
	b.forceSync.life = ctx
	// After wireCloud: the Chameleon refresh and the support snapshot bind
	// the cloud jobs' transport and heartbeat.
	wireStockRoutes(b)
	if broker := os.Getenv("OSI_CLOUD_BROKER_URL"); broker != "" && !b.importHeld {
		var connect cloudConnect
		password := os.Getenv("DEVICE_MQTT_PASSWORD")
		connect, err = resolveCloudConnect(os.Getenv("DEVICE_EUI"), password)
		if err == nil {
			if jsvalue.Trim(password) == "" {
				log.Print("cloud MQTT: gateway is not linked, no connection started")
			} else {
				// Every dial needs the current link, reconnects included.
				b.cloud, err = cloudmqtt.Start(ctx, b.cloudDialGate(ctx, beforeDial), broker, connect.ClientID, connect.User, connect.Password, imagePath)
			}
		}
	}
	if err != nil {
		log.Printf("cloud MQTT: %v", err)
	}
	defer b.cloud.Close()
	kiwi := &kiwiIngest{}
	s2120 := &s2120Ingest{}
	loRain := newProductionLoRainIngest(b)
	eventTraceIngest(b.ingest)
	b.ingest.Handle("kiwi", func(ctx context.Context, u ingest.Uplink) error { return kiwi.handle(b, ctx, u) })
	b.ingest.Handle("s2120", func(ctx context.Context, u ingest.Uplink) error { return s2120.handle(b, ctx, u) })
	b.ingest.Handle("lorain", func(ctx context.Context, u ingest.Uplink) error { return loRain.handle(b, ctx, u) })
	lsn50 := &lsn50DendroIngest{}
	b.ingest.Handle("lsn50", func(ctx context.Context, u ingest.Uplink) error { return lsn50.handle(b, ctx, u) })
	watermark := &watermarkIngest{}
	b.ingest.Handle("watermark", func(ctx context.Context, u ingest.Uplink) error { return watermark.handle(b, ctx, u) })
	uc512 := &uc512Ingest{}
	b.ingest.Handle("uc512", func(ctx context.Context, u ingest.Uplink) error { return uc512.handle(b, ctx, u) })
	sdi12 := &sdi12Ingest{}
	radio := &b.radio
	b.ingest.Handle("sdi12", func(ctx context.Context, u ingest.Uplink) error { return sdi12.handle(b, ctx, u) })
	// The separate Field testing tab is disabled in the shipped flows.
	// Stop ordered ingestion before closing its private radio database.
	defer func() {
		if err := radio.close(); err != nil {
			log.Printf("close radio database: %v", err)
		}
	}()
	b.ingest.Handle("radio", func(ctx context.Context, u ingest.Uplink) error { return radio.handle(b, ctx, u) })
	b.ingest.HandleOnReceipt("kiwi telemetry", b.publishKiwiTelemetry)
	if valveUplink.fn != nil {
		b.ingest.HandleDeferred(valveUplink.name, func(ctx context.Context, u ingest.Uplink) (func() error, error) {
			return valveUplink.fn(b, ctx, u)
		})
	}
	// Off, with no connection, unless AGROSCOPE_FORWARD_ENABLED is set.
	agroscope := &agroscopeForward{}
	if !b.importHeld {
		agroscope = newAgroscopeForward(ctx, beforeDial, startAgroscopeMQTT)
	}
	defer agroscope.close()
	b.ingest.HandleOnReceipt("agroscope forward", agroscope.handle)
	if broker := os.Getenv("OSI_EDGE_MQTT_URL"); broker != "" && !b.importHeld {
		if err := b.ingest.Start(ctx, broker, "nodered", beforeDial); err != nil {
			return fmt.Errorf("local MQTT: %w", err)
		}
		defer b.ingest.Stop()
		select {
		case <-b.ingest.Ready():
		case <-ctx.Done():
			return nil
		case <-time.After(30 * time.Second):
			return fmt.Errorf("local MQTT: no subscription after 30 s")
		}
	}
	eventTraceSchedulerBoot()
	if b.importHeld {
		defer b.startImportHeldTimers(ctx)()
	} else {
		defer b.startTimers(ctx)()
	}
	server := &http.Server{
		Addr:              address,
		ReadHeaderTimeout: 10 * time.Second,
		Handler:           b,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	defer closeOnCancellation(ctx, "HTTP", server.Close)()
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// closeOnCancellation closes a resource as soon as ctx is cancelled, or when
// the returned function runs, whichever comes first, and waits for the close.
func closeOnCancellation(ctx context.Context, name string, closeResource func() error) func() {
	done := make(chan struct{})
	closeAndSignal := func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				log.Printf("close %s panic: %v", name, p)
			}
		}()
		if err := closeResource(); err != nil {
			log.Printf("close %s: %v", name, err)
		}
	}
	stop := context.AfterFunc(ctx, closeAndSignal)
	return func() {
		if stop() {
			closeAndSignal()
		}
		<-done
	}
}

func openDB(path string) (*farmDB, error) {
	return openDBContext(context.Background(), path)
}

func openDBContext(parent context.Context, path string) (*farmDB, error) {
	return openDBGuarded(parent, path, nil)
}

// openDBGuarded is openDBContext with an optional check between connecting and
// the first write. With a guard, the DSN leaves out journal_mode(WAL) and
// synchronous(NORMAL), which the driver would otherwise apply while creating
// the connection. SQLite loads the schema for synchronous, and on a WAL
// database that opens the WAL, creating it and the -shm. The connection is
// created with Ping (a SELECT 1 and the remaining connection-local pragmas,
// none of which reads the schema), the guard runs, and only then synchronous
// is set, WAL is enabled and the startup health is recorded. Connections the
// pool opens after the guard carry synchronous(NORMAL) in their DSN. A WAL
// database stays WAL for later connections, so journal_mode is redundant once
// the explicit statement below has run. Without a guard it is exactly the
// former openDBContext.
func openDBGuarded(parent context.Context, path string, guard func(context.Context) error) (*farmDB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := func(omit ...string) string {
		var pragmas []string
		for _, pragma := range sharedConnectionPragmas {
			if name, _, _ := strings.Cut(pragma, "("); !slices.Contains(omit, name) {
				pragmas = append(pragmas, pragma)
			}
		}
		u := url.URL{Scheme: "file", Path: absolute}
		u.RawQuery = url.Values{"mode": {"rw"}, "_pragma": pragmas}.Encode()
		return u.String()
	}
	pool, err := sql.Open(nodeTextDriver, dsn())
	if err != nil {
		return nil, err
	}
	var guarded *guardedConnector
	if guard != nil {
		// sql.Open has not connected; only its registered driver is kept.
		guarded = &guardedConnector{driver: pool.Driver()}
		guarded.use(dsn("journal_mode", "synchronous"))
		if err := pool.Close(); err != nil {
			return nil, err
		}
		pool = sql.OpenDB(guarded)
	}
	// osi-db-helper serves every farming.db statement of the flows, the
	// command ledger's included, on ONE shared connection through a FIFO
	// queue (ensureSharedDatabase + enqueueOperation). The backend copies
	// that topology: one connection for reads and writes, kept open.
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	pool.SetConnMaxLifetime(0)
	pool.SetConnMaxIdleTime(0)

	db := &farmDB{path: absolute, pool: pool}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if guard != nil {
		if err := pool.PingContext(ctx); err != nil {
			db.Close()
			return nil, err
		}
		if err := guard(ctx); err != nil {
			db.Close()
			return nil, err
		}
		guarded.use(dsn("journal_mode"))
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous=NORMAL"); err != nil {
			db.Close()
			return nil, fmt.Errorf("set database synchronous: %w", err)
		}
	}
	var mode string
	err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
	if err != nil || mode != "wal" {
		db.Close()
		if err != nil {
			return nil, fmt.Errorf("enable database WAL: %w", err)
		}
		return nil, fmt.Errorf("expected database WAL mode, got %q", mode)
	}
	db.recordSyncStartupHealth(ctx, absolute, mode)
	var version string
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err == nil {
		log.Printf("SQLite version %s", version)
	} else {
		log.Printf("SQLite version query: %v", err)
	}
	return db, nil
}

// guardedConnector opens the guarded pool's connections with the current DSN.
// The pool discards a connection whose transaction context is cancelled, so
// the DSN used after the guard has to carry the deferred pragma.
type guardedConnector struct {
	driver driver.Driver
	dsn    atomic.Pointer[string]
}

func (c *guardedConnector) use(dsn string)        { c.dsn.Store(&dsn) }
func (c *guardedConnector) Driver() driver.Driver { return c.driver }
func (c *guardedConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(*c.dsn.Load())
}

// sharedConnectionPragmas are osi-db-helper's PRAGMAS, in its order, applied
// by the driver to the connection when it opens (osi-db-helper/index.js:14-20).
var sharedConnectionPragmas = []string{
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"foreign_keys(ON)",
	"busy_timeout(5000)",
	"wal_autocheckpoint(1000)",
}

func imagePath(path string) string {
	if root := os.Getenv("OSI_EDGE_DATA_ROOT"); root != "" {
		return filepath.Join(root, path)
	}
	return path
}

// The valve branch registers its device-writer preparation from valve_uplink.go.
var valveUplink struct {
	name string
	fn   func(*backend, context.Context, ingest.Uplink) (func() error, error)
}

func registerUplink(name string, fn func(*backend, context.Context, ingest.Uplink) (func() error, error)) {
	valveUplink.name, valveUplink.fn = name, fn
}
