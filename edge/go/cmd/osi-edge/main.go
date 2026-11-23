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

	address := os.Getenv("OSI_EDGE_HTTP_ADDR")
	if address == "" {
		address = ":1880"
	}
	server := &http.Server{
		Addr:              address,
		ReadHeaderTimeout: 10 * time.Second,
		Handler:           &backend{db: db, testHooks: os.Getenv("OSI_EDGE_TEST_HOOKS") == "1"},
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
	return db, nil
}

func imagePath(path string) string {
	if root := os.Getenv("OSI_EDGE_DATA_ROOT"); root != "" {
		return filepath.Join(root, path)
	}
	return path
}
