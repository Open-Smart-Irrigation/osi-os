package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"osi-edge/internal/cloudmqtt"
	"osi-edge/internal/ingest"

	_ "modernc.org/sqlite"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	path := os.Getenv("OSI_EDGE_DB")
	if path == "" {
		path = imagePath("/data/db/farming.db")
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	refreshSessionsOnce(db)

	address := os.Getenv("OSI_EDGE_HTTP_ADDR")
	if address == "" {
		address = ":1880"
	}
	b := &backend{db: db, testHooks: os.Getenv("OSI_EDGE_TEST_HOOKS") == "1", ingest: ingest.New()}
	b.cloud, err = cloudmqtt.Start(os.Getenv("OSI_CLOUD_BROKER_URL"), os.Getenv("DEVICE_EUI"), os.Getenv("DEVICE_MQTT_PASSWORD"), imagePath)
	if err != nil {
		log.Printf("cloud MQTT: %v", err)
	}
	defer b.cloud.Close()
	for _, h := range uplinkHandlers {
		b.ingest.Handle(h.name, func(ctx context.Context, u ingest.Uplink) error { return h.fn(b, ctx, u) })
	}
	if broker := os.Getenv("OSI_EDGE_MQTT_URL"); broker != "" {
		if err := b.ingest.Start(broker, "nodered"); err != nil {
			return fmt.Errorf("local MQTT: %w", err)
		}
		select {
		case <-b.ingest.Ready():
		case <-time.After(30 * time.Second):
			return fmt.Errorf("local MQTT: no subscription after 30 s")
		}
		defer b.ingest.Stop()
	}
	stopTimers := b.startTimers()
	defer stopTimers()
	server := &http.Server{
		Addr:              address,
		ReadHeaderTimeout: 10 * time.Second,
		Handler:           b,
	}
	return server.ListenAndServe()
}

func openDB(path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: absolute}
	dsn.RawQuery = url.Values{
		"mode":    {"rw"},
		"_pragma": {"busy_timeout(5000)", "synchronous(NORMAL)", "foreign_keys(ON)"},
	}.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mode string
	err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
	if err != nil || mode != "wal" {
		db.Close()
		if err != nil {
			return nil, fmt.Errorf("enable database WAL: %w", err)
		}
		return nil, fmt.Errorf("expected database WAL mode, got %q", mode)
	}
	var version string
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err == nil {
		log.Printf("SQLite version %s", version)
	} else {
		log.Printf("SQLite version query: %v", err)
	}
	return db, nil
}

func imagePath(path string) string {
	if root := os.Getenv("OSI_EDGE_DATA_ROOT"); root != "" {
		return filepath.Join(root, path)
	}
	return path
}

// Uplink handlers register from their own files:
//
//	func init() { registerUplink("kiwi", (*backend).ingestKiwi) }
type uplinkHandler struct {
	name string
	fn   func(b *backend, ctx context.Context, u ingest.Uplink) error
}

var uplinkHandlers []uplinkHandler

func registerUplink(name string, fn func(b *backend, ctx context.Context, u ingest.Uplink) error) {
	uplinkHandlers = append(uplinkHandlers, uplinkHandler{name, fn})
}
