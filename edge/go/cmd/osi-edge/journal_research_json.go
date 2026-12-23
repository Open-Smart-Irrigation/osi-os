package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const journalResearchJSONPath = "/api/journal/export.json"

func init() {
	registerWithCatch("GET", "/api/journal/export.json", (*backend).getJournalResearchJSON, journalReadCatch)
}

func (b *backend) getJournalResearchJSON(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	b.serveJournalResearchJSON(w, r, false)
}

func (b *backend) serveJournalResearchJSON(w http.ResponseWriter, r *http.Request, userSurface bool) {
	b.serveJournalResearch(w, r, userSurface, journalResearchJSONPath, "application/json; charset=utf-8", ".json", (*journalResearch).writeJSON)
}

func (b *backend) serveJournalResearch(w http.ResponseWriter, r *http.Request, userSurface bool, path, mediaType, extension string,
	render func(*journalResearch, context.Context, journalResearchStamp, func(string) error) error) {
	ctx := r.Context()
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != path {
		sendJournalNotFound(w)
		return
	}

	// The factory stages these headers before selection and commits them
	// only when the first export chunk is written.
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Disposition", `attachment; filename="journal-`+time.Now().UTC().Format(time.DateOnly)+extension+`"`)
	started := false
	defer func() {
		if problem := recover(); problem != nil {
			if started && problem != http.ErrAbortHandler {
				log.Printf("Journal export %s aborted (%T)", extension, problem)
				panic(http.ErrAbortHandler)
			}
			panic(problem)
		}
	}()

	err := b.withJournalResearch(ctx, principal, scopedAccess(), httpbody.ParseQuery(r.URL.RawQuery), func(reader *journalResearch) error {
		dataset, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		export, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		stamp := journalResearchStamp{
			DatasetID: dataset.String(), ExportID: export.String(), GeneratedAt: jsdate.ISOString(time.Now()),
			Build: runtimeFirmwareVersion(), Commit: os.Getenv("FIRMWARE_COMMIT"),
		}
		return render(reader, ctx, stamp, func(chunk string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !started {
				w.WriteHeader(http.StatusOK)
				started = true
			}
			return writeJournalExportChunks(ctx, w, journalExportWriteStall, chunk)
		})
	})
	if err == nil {
		return
	}
	if started {
		log.Printf("Journal export %s aborted (%T)", extension, err)
		panic(http.ErrAbortHandler)
	}
	var problem *journalReadProblem
	if errors.As(err, &problem) {
		sendJournalProblem(w, *problem)
		return
	}
	sendJournalProblem(w, journalReadError)
}

func (r *journalResearch) writeJSON(ctx context.Context, stamp journalResearchStamp, write func(string) error) error {
	metadata, err := r.metadata(stamp)
	if err != nil {
		return err
	}
	encodedMeta, err := jsvalue.Stringify(metadata)
	if err != nil {
		return err
	}
	if err := write(`{"schema":"osi-journal-research-v1","research_metadata":` + string(encodedMeta) + `,"entries":[`); err != nil {
		return err
	}

	entries, values := newResearchArrayHash(), newResearchArrayHash()
	err = r.eachPage(ctx, func(page []jsvalue.Value) error {
		for _, entry := range page {
			serialized, err := jsvalue.Stringify(journalResearchEntry(entry))
			if err != nil {
				return err
			}
			separator := ""
			if entries.count != 0 {
				separator = ","
			}
			entries.add(serialized)
			if err := write(separator + string(serialized)); err != nil {
				return err
			}
			for _, row := range journalResearchValueRows(entry) {
				serialized, err := jsvalue.Stringify(row)
				if err != nil {
					return err
				}
				values.add(serialized)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	p := jsvalue.Property
	footer, err := jsvalue.Stringify(jsvalue.Obj(
		p("record_counts", metadata.Get("record_counts")),
		p("checksums", jsvalue.Obj(
			p("research_metadata_sha256", jsvalue.Str(journalResearchSHA(encodedMeta))),
			p("entries_sha256", jsvalue.Str(entries.finish())),
			p("values_sha256", jsvalue.Str(values.finish())),
		)),
	))
	if err != nil {
		return err
	}
	return write(`],` + string(footer[1:]))
}
