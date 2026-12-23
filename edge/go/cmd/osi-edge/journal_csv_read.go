package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"time"
	"unicode/utf16"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const (
	journalExportChunkSize  = 64 * 1024
	journalExportWriteStall = 30 * time.Second
)

func init() {
	registerWithCatch("GET", "/api/journal/export.csv", (*backend).getJournalCSV, journalReadCatch)
}

func (b *backend) getJournalCSV(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalCSV(w, r, false)
}

func (b *backend) serveJournalCSV(w http.ResponseWriter, r *http.Request, userSurface bool) {
	ctx := r.Context()
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/journal/export.csv" {
		sendJournalNotFound(w)
		return
	}

	query := httpbody.ParseQuery(r.URL.RawQuery)
	query.Fields = journalExportFilters(query.Fields)
	started := false
	defer func() {
		if problem := recover(); problem != nil {
			if started && problem != http.ErrAbortHandler {
				log.Printf("Journal CSV stream aborted (%T)", problem)
				panic(http.ErrAbortHandler)
			}
			panic(problem)
		}
	}()
	err := b.db.withReadSnapshot(ctx, func(q farmReadQueries) error {
		sel, err := parseJournalEntrySelection(query)
		if err != nil {
			return err
		}
		return b.exportJournalCSV(ctx, q, principal, scopedAccess(), sel, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Content-Disposition", `attachment; filename="journal-`+time.Now().UTC().Format(time.DateOnly)+`.csv"`)
			w.WriteHeader(http.StatusOK)
			started = true
			return nil
		}, func(chunk string) error {
			return writeJournalExportChunks(ctx, w, journalExportWriteStall, chunk)
		})
	})
	if err == nil {
		return
	}
	if started {
		log.Printf("Journal CSV stream aborted (%T)", err)
		panic(http.ErrAbortHandler)
	}
	var width *journalCSVWidth
	var problem *journalReadProblem
	switch {
	case errors.As(err, &width):
		sendJournalJSON(w, http.StatusRequestEntityTooLarge, width.json())
	case errors.As(err, &problem):
		sendJournalProblem(w, *problem)
	default:
		sendJournalProblem(w, journalReadError)
	}
}

func journalExportFilters(fields []jsvalue.Field) []jsvalue.Field {
	out := make([]jsvalue.Field, 0, len(fields))
	for _, field := range fields {
		switch string(utf16.Decode(field.Key)) {
		case "cursor", "limit":
		default:
			out = append(out, field)
		}
	}
	return out
}

func writeJournalExportChunks(ctx context.Context, w http.ResponseWriter, stall time.Duration, data string) error {
	control := http.NewResponseController(w)
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := control.SetWriteDeadline(time.Now().Add(stall)); err != nil {
			return err
		}
		length := min(len(data), journalExportChunkSize)
		n, err := io.WriteString(w, data[:length])
		if err != nil {
			return err
		}
		if n != length {
			return io.ErrShortWrite
		}
		if err := control.Flush(); err != nil {
			return err
		}
		if err := control.SetWriteDeadline(time.Time{}); err != nil {
			return err
		}
		data = data[length:]
	}
	return nil
}
