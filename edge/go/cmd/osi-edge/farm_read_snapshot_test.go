package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	snapshotActor  = "51010000-0000-4000-8000-000000000001"
	snapshotLive   = "51030000-0000-4000-8000-000000000001"
	snapshotClosed = "51030000-0000-4000-8000-000000000002"
)

func openSnapshotFixture(t *testing.T) *farmDB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "farm #? %.db")
	writeFixture(t, path, readFixture(t, "../../../../database/farming.db"))
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	setup := readFixture(t, "../../../harness/fixtures/wp15-entries-snapshot.sql")
	if _, err := db.ExecContext(context.Background(), string(setup)); err != nil {
		t.Fatal(err)
	}
	return db
}

type snapshotPage struct {
	Rows   [][5]string `json:"rows"`
	Anchor [2]string   `json:"anchor"`
}

func TestFarmReadSnapshotJournalEntries(t *testing.T) {
	for _, mode := range []string{"legacy", "scoped"} {
		t.Run(mode, func(t *testing.T) {
			db := openSnapshotFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			b := &backend{db: db}
			run := db.withReadSnapshot
			control := os.Getenv("OSI_TEST_JOURNAL_SNAPSHOT_CONTROL")
			if control == "shared" {
				run = func(ctx context.Context, read func(farmReadQueries) error) error {
					tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
					if err != nil {
						return err
					}
					defer tx.Rollback()
					if err := read(tx); err != nil {
						return err
					}
					return tx.Commit()
				}
			}
			write := string(readFixture(t, "../../../harness/fixtures/wp15-entries-snapshot-writer.sql"))
			writer := func() error {
				deadline, stop := context.WithTimeout(ctx, 2*time.Second)
				defer stop()
				done := make(chan error, 1)
				go func() {
					err := db.withImmediateTx(deadline, func(conn *farmConn) error {
						_, err := conn.ExecContext(deadline, write)
						return err
					})
					if err == nil {
						err = assertSnapshotWriterRows(deadline, db)
					}
					done <- err
				}()
				if err := <-done; err != nil {
					return fmt.Errorf("writer did not commit while reader paused: %w", err)
				}
				return nil
			}
			var old, fresh snapshotPage
			for i, result := range []*snapshotPage{&old, &fresh} {
				err := run(ctx, func(q farmReadQueries) error {
					if mode == "scoped" {
						scope, err := b.resolveScopeWithInvalidationRetry(ctx, q, storedOf(snapshotActor))
						if err != nil {
							return err
						}
						if scope.disabled {
							return errors.New("fixture viewer is disabled")
						}
					}
					pause := func() error { return nil }
					if i == 0 {
						pause = writer
					}
					page, err := readSnapshotControlPage(ctx, q, db, mode, control, pause)
					*result = page
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			wantOld := snapshotPage{
				Rows: [][5]string{
					{snapshotLive, "old-note", "old-value", "old-live", ""},
					{snapshotClosed, "old-note", "old-value", "", "old-closed"},
				},
				Anchor: [2]string{"2026-06-01T22:00:00.000Z", snapshotClosed},
			}
			wantFresh := snapshotPage{
				Rows: [][5]string{
					{snapshotClosed, "new-note", "new-value", "", "new-closed"},
					{snapshotLive, "new-note", "new-value", "new-live", ""},
				},
				Anchor: [2]string{"2026-06-01T22:30:00.000Z", snapshotLive},
			}
			if !reflect.DeepEqual(old, wantOld) || !reflect.DeepEqual(fresh, wantFresh) {
				t.Fatalf("mixed snapshot generation: old=%+v fresh=%+v", old, fresh)
			}
			trace, err := json.Marshal(struct {
				Mode  string       `json:"mode"`
				Old   snapshotPage `json:"old"`
				Fresh snapshotPage `json:"fresh"`
			}{mode, old, fresh})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("WP15-SNAPSHOT %s", trace)
		})
	}
}

func assertSnapshotWriterRows(ctx context.Context, db *farmDB) error {
	for _, query := range []string{
		"SELECT count(*) FROM journal_entries WHERE note='new-note'",
		"SELECT count(*) FROM journal_entry_values WHERE value_text='new-value'",
		"SELECT count(*) FROM journal_crop_cycles WHERE variety IN ('new-live','new-closed')",
	} {
		var n int
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			return err
		}
		if n != 2 {
			return fmt.Errorf("writer readback = %d, want 2 for %q", n, query)
		}
	}
	return nil
}

// This reader is the database control, before any Entries handler exists.
func readSnapshotControlPage(ctx context.Context, q farmReadQueries, main *farmDB, mode, control string, pause func() error) (snapshotPage, error) {
	var page snapshotPage
	query := "SELECT entry_uuid,note,occurred_start,plot_uuid FROM journal_entries WHERE gateway_device_eui=? AND deleted_at IS NULL AND status=?"
	args := []any{"0016C001F1000001", "final"}
	if mode == "legacy" {
		query += " AND owner_user_uuid=? AND user_id=?"
		args = append(args, snapshotActor, 5101)
	}
	rows, err := queryZones(ctx, q, query+" ORDER BY occurred_start DESC,entry_uuid ASC LIMIT 3", args...)
	if err != nil {
		return page, err
	}
	if len(rows) != 3 {
		return page, fmt.Errorf("expected two visible rows and one extra, got %d", len(rows))
	}
	if err := pause(); err != nil {
		return page, err
	}
	page.Rows = make([][5]string, 2)
	var ids, plots []any
	for i, row := range rows[:2] {
		id := row.Get("entry_uuid").MustString()
		page.Rows[i][0] = id
		page.Rows[i][1] = row.Get("note").MustString()
		ids = append(ids, id)
		plots = append(plots, row.Get("plot_uuid").MustString())
	}
	page.Anchor = [2]string{rows[1].Get("occurred_start").MustString(), page.Rows[1][0]}

	for _, child := range []struct {
		name, sql, key, value string
		args                  []any
		match                 []any
		column                int
	}{
		{"values", "SELECT entry_uuid,value_text FROM journal_entry_values WHERE entry_uuid IN (?,?) ORDER BY entry_uuid,group_index,attribute_code",
			"entry_uuid", "value_text", ids, ids, 2},
		{"live", "SELECT p.plot_uuid,c.variety FROM journal_crop_cycle_plots p JOIN journal_crop_cycles c ON c.cycle_uuid=p.cycle_uuid AND c.deleted_at IS NULL WHERE p.ends_on IS NULL AND p.plot_uuid IN (?,?)",
			"plot_uuid", "variety", plots, plots, 3},
		{"closed", "SELECT p.closed_by_entry_uuid AS entry_uuid,c.variety FROM journal_crop_cycle_plots p JOIN journal_crop_cycles c ON c.cycle_uuid=p.cycle_uuid AND c.deleted_at IS NULL WHERE p.closed_by_entry_uuid IN (?,?)",
			"entry_uuid", "variety", ids, ids, 4},
	} {
		reader := q
		if control == child.name {
			reader = main
		}
		dependents, err := queryZones(ctx, reader, child.sql, child.args...)
		if err != nil {
			return page, err
		}
		for _, row := range dependents {
			for i, key := range child.match {
				if row.Get(child.key).MustString() == key {
					page.Rows[i][child.column] = row.Get(child.value).MustString()
				}
			}
		}
	}
	return page, nil
}

func TestFarmReadSnapshotReadOnly(t *testing.T) {
	db := openSnapshotFixture(t)
	ctx := context.Background()
	err := db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		for name, want := range map[string]int{"query_only": 1, "foreign_keys": 1, "busy_timeout": 5000} {
			var got int
			if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("%s = %d, want %d", name, got, want)
			}
		}
		tx := q.(farmReadSnapshot).tx
		if _, err := tx.ExecContext(ctx, "PRAGMA query_only=OFF"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE users SET disabled_at='2026-06-02T07:00:00.000Z' WHERE id=5101")
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&255 != 8 {
			return fmt.Errorf("expected SQLITE_READONLY after disabling query_only, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "absent.db")
	missing := &farmDB{path: path}
	err = missing.withReadSnapshot(ctx, func(farmReadQueries) error {
		t.Error("opened nonexistent read-only DB")
		return nil
	})
	if err == nil {
		t.Fatal("expected read-only open to fail")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path changed: %v", err)
	}
}

func TestFarmReadSnapshotCleanup(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel-%t", cancelRequest), func(t *testing.T) {
			db := openSnapshotFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("fixture callback failed")
			if cancelRequest {
				failure = context.Canceled
			}
			err := db.withReadSnapshot(ctx, func(q farmReadQueries) error {
				var n int
				if err := q.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil {
					return err
				}
				if _, err := db.ExecContext(ctx, "UPDATE users SET disabled_at='2026-06-02T07:00:00.000Z' WHERE id=5101"); err != nil {
					return err
				}
				if cancelRequest {
					cancel()
					return ctx.Err()
				}
				return failure
			})
			if !errors.Is(err, failure) {
				t.Fatalf("snapshot error = %v, want %v", err, failure)
			}
			var busy, logFrames, checkpointed int
			err = db.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed)
			if err != nil || busy != 0 {
				t.Fatalf("snapshot outlived the request: busy=%d err=%v", busy, err)
			}
		})
	}
}

type invalidatedSnapshotScope struct {
	farmReadQueries
	invalidate func(int) error
	loads      int
}

func (s *invalidatedSnapshotScope) QueryContext(ctx context.Context, query string, args ...any) (*farmRows, error) {
	if strings.Contains(query, "FROM irrigation_zones") {
		s.loads++
		if err := s.invalidate(s.loads); err != nil {
			return nil, err
		}
	}
	return s.farmReadQueries.QueryContext(ctx, query, args...)
}

func TestFarmReadSnapshotScopeRetry(t *testing.T) {
	for _, invalidations := range []int{1, 2} {
		t.Run(fmt.Sprintf("invalidate-%d", invalidations), func(t *testing.T) {
			db := openSnapshotFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			b := &backend{db: db}
			uuid := storedOf(snapshotActor)
			err := db.withReadSnapshot(ctx, func(q farmReadQueries) error {
				reader := &invalidatedSnapshotScope{farmReadQueries: q, invalidate: func(load int) error {
					if load == 1 {
						if _, err := db.ExecContext(ctx, "UPDATE users SET disabled_at='2026-06-02T07:00:00.000Z' WHERE id=5101"); err != nil {
							return err
						}
					}
					if load <= invalidations {
						b.invalidateScope(uuid)
					}
					return nil
				}}
				got, err := b.resolveScopeWithInvalidationRetry(ctx, reader, uuid)
				if reader.loads != 2 {
					return fmt.Errorf("scope loaded %d times, want 2", reader.loads)
				}
				if invalidations == 2 {
					if !errors.Is(err, errScopeChangedDuringRead) {
						return fmt.Errorf("want retried invalidation error, got %v", err)
					}
					return nil
				}
				if err != nil {
					return err
				}
				if got.disabled {
					return errors.New("scope retry escaped the pinned WAL generation")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			b.invalidateScope(uuid)
			got, err := b.resolveScope(ctx, uuid)
			if err != nil || !got.disabled {
				t.Fatalf("fresh shared scope missed the committed disable: %+v %v", got, err)
			}
		})
	}
}
